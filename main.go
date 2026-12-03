package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/joho/godotenv"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

const octopusDownloadAdvisoryLock int64 = 4_291_410_001

var errDownloadInProgress = errors.New("an Octopus download is already running")

type manualBackfillRequest struct {
	PeriodFrom string `json:"period_from"`
	PeriodTo   string `json:"period_to"`
	UsageType  string `json:"usage_type"`
}

type backfillRequest struct {
	PeriodFrom time.Time
	PeriodTo   time.Time
	UsageType  string
}

// backfillFieldNames lets the one validator name the offending input the way
// its caller spelled it: a JSON field or a command-line flag.
type backfillFieldNames struct {
	from, to, usageType string
}

var (
	jsonBackfillFields = backfillFieldNames{from: "period_from", to: "period_to", usageType: "usage_type"}
	flagBackfillFields = backfillFieldNames{from: "-backfill-from", to: "-backfill-to", usageType: "-backfill-type"}
)

type cliConfig struct {
	listenAddr string
	backfill   *backfillRequest
}

// parseFlags reads and validates the command line without touching the
// environment or the database, so a mistake is reported before anything is
// connected. Usage text for -h is written to usage.
func parseFlags(args []string, usage io.Writer) (cliConfig, error) {
	flags := flag.NewFlagSet("octopus-dl", flag.ContinueOnError)
	// The caller reports errors; only -h should print the usage text.
	flags.SetOutput(io.Discard)
	backfillFrom := flags.String("backfill-from", "", "RFC3339 `timestamp` to start an Octopus backfill from, e.g. 2026-04-10T00:00:00Z. Requires -backfill-to.")
	backfillTo := flags.String("backfill-to", "", "RFC3339 `timestamp` to end an Octopus backfill at, e.g. 2026-04-12T00:00:00Z. Requires -backfill-from.")
	backfillType := flags.String("backfill-type", "both", "Octopus usage `type` to backfill: electricity, gas, or both. Requires both -backfill-from and -backfill-to.")
	listenAddr := flags.String("listen-addr", "", "Serve a manual-run HTTP endpoint at this `address` instead of running once. The endpoint is unauthenticated, so bind it to loopback, e.g. 127.0.0.1:8790. Cannot be combined with the backfill flags.")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			flags.SetOutput(usage)
			flags.Usage()
		}
		return cliConfig{}, err
	}

	// -backfill-type has a default, so only Visit can tell whether it was given.
	backfillTypeSet := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "backfill-type" {
			backfillTypeSet = true
		}
	})
	boundsGiven := *backfillFrom != "" || *backfillTo != ""

	config := cliConfig{listenAddr: *listenAddr}
	switch {
	case config.listenAddr != "" && (boundsGiven || backfillTypeSet):
		return cliConfig{}, errors.New("-listen-addr cannot be combined with -backfill-from, -backfill-to or -backfill-type")
	case boundsGiven:
		backfill, err := parseBackfillRequest(*backfillFrom, *backfillTo, *backfillType, flagBackfillFields)
		if err != nil {
			return cliConfig{}, err
		}
		config.backfill = backfill
	case backfillTypeSet:
		return cliConfig{}, errors.New("-backfill-type requires both -backfill-from and -backfill-to")
	}
	return config, nil
}

func main() {
	config, err := parseFlags(os.Args[1:], os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "octopus-dl: %v\nRun with -h for usage.\n", err)
		os.Exit(2)
	}

	// .env is optional: the systemd unit supplies configuration via the
	// environment, so a missing file is not fatal.
	if err := godotenv.Load(); err != nil {
		log.Printf("No .env file loaded (%v); relying on the environment.", err)
	}

	db := initDB()
	if config.listenAddr != "" {
		log.Fatal(serveManualRunEndpoint(config.listenAddr, func(backfill *backfillRequest) error {
			return withDownloadLock(db, func(lockedDB *gorm.DB) error {
				if backfill == nil {
					return runDailyDownload(lockedDB)
				}
				return runBackfill(lockedDB, *backfill)
			})
		}))
	}

	if config.backfill != nil {
		if err := withDownloadLock(db, func(lockedDB *gorm.DB) error {
			return runBackfill(lockedDB, *config.backfill)
		}); err != nil {
			log.Fatal(err)
		}
		return
	}

	if err := withDownloadLock(db, runDailyDownload); err != nil {
		log.Fatal(err)
	}
}

func withDownloadLock(db *gorm.DB, run func(*gorm.DB) error) error {
	return db.Connection(func(lockedDB *gorm.DB) error {
		var acquired bool
		if err := lockedDB.Raw("SELECT pg_try_advisory_lock(?)", octopusDownloadAdvisoryLock).Scan(&acquired).Error; err != nil {
			return fmt.Errorf("acquiring Octopus download lock: %w", err)
		}
		if !acquired {
			return errDownloadInProgress
		}
		defer func() {
			if err := lockedDB.Exec("SELECT pg_advisory_unlock(?)", octopusDownloadAdvisoryLock).Error; err != nil {
				log.Printf("Releasing Octopus download lock: %v", err)
			}
		}()
		// Raw(...).Scan(&acquired) records the bool destination in GORM's
		// statement metadata. Reset that statement while retaining the pinned
		// connection, otherwise a later Create([]Usage) reuses the bool schema
		// and panics in GORM's reflection code.
		return run(lockedDB.Session(&gorm.Session{NewDB: true}))
	})
}

func runDailyDownload(db *gorm.DB) error {
	var failures []error
	if err := OctopusElectricityTask(db); err != nil {
		failures = append(failures, fmt.Errorf("Octopus electricity download failed: %w", err))
	}
	if err := OctopusGasTask(db); err != nil {
		failures = append(failures, fmt.Errorf("Octopus gas download failed: %w", err))
	}
	return errors.Join(failures...)
}

func serveManualRunEndpoint(listenAddr string, run func(*backfillRequest) error) error {
	server := newManualRunServer(listenAddr, run)
	log.Printf("Serving manual Octopus download endpoint on %s", listenAddr)
	return server.ListenAndServe()
}

func newManualRunServer(listenAddr string, run func(*backfillRequest) error) *http.Server {
	return &http.Server{
		Addr:              listenAddr,
		Handler:           manualRunHandler(run),
		ReadHeaderTimeout: 5 * time.Second,
		// Bounds a client that trickles its request body. There is
		// deliberately no WriteTimeout: a run is synchronous and can take far
		// longer than any sensible write deadline.
		ReadTimeout: 15 * time.Second,
	}
}

func manualRunHandler(run func(*backfillRequest) error) http.Handler {
	var running atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /run", func(w http.ResponseWriter, r *http.Request) {
		backfill, err := decodeManualBackfillRequest(w, r)
		if err != nil {
			status := http.StatusBadRequest
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				status = http.StatusRequestEntityTooLarge
			}
			http.Error(w, err.Error(), status)
			return
		}

		if !running.CompareAndSwap(false, true) {
			http.Error(w, "an Octopus download is already running", http.StatusConflict)
			return
		}
		defer running.Store(false)

		if err := run(backfill); err != nil {
			if errors.Is(err, errDownloadInProgress) {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			log.Printf("Manual Octopus download failed: %v", err)
			http.Error(w, "Octopus download failed", http.StatusBadGateway)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "completed"})
	})

	return mux
}

func decodeManualBackfillRequest(w http.ResponseWriter, r *http.Request) (*backfillRequest, error) {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	decoder.DisallowUnknownFields()
	var request manualBackfillRequest
	if err := decoder.Decode(&request); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, fmt.Errorf("invalid JSON request: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, fmt.Errorf("invalid JSON request: %w", err)
		}
		return nil, errors.New("invalid JSON request: body must contain one object")
	}

	if request.PeriodFrom == "" && request.PeriodTo == "" && request.UsageType == "" {
		return nil, nil
	}
	return parseBackfillRequest(request.PeriodFrom, request.PeriodTo, request.UsageType, jsonBackfillFields)
}

func parseBackfillRequest(from, to, usageType string, names backfillFieldNames) (*backfillRequest, error) {
	if from == "" || to == "" {
		return nil, fmt.Errorf("%s and %s must both be provided", names.from, names.to)
	}

	periodFrom, err := time.Parse(time.RFC3339, from)
	if err != nil {
		return nil, fmt.Errorf("invalid %s: %w", names.from, err)
	}
	periodTo, err := time.Parse(time.RFC3339, to)
	if err != nil {
		return nil, fmt.Errorf("invalid %s: %w", names.to, err)
	}
	if !periodFrom.Before(periodTo) {
		return nil, fmt.Errorf("%s must be before %s", names.from, names.to)
	}

	usageType = strings.ToLower(usageType)
	if usageType == "" {
		usageType = "both"
	}
	if usageType != "electricity" && usageType != "gas" && usageType != "both" {
		return nil, fmt.Errorf("%s must be electricity, gas, or both", names.usageType)
	}
	return &backfillRequest{PeriodFrom: periodFrom, PeriodTo: periodTo, UsageType: usageType}, nil
}

func runBackfill(db *gorm.DB, backfill backfillRequest) error {
	fmt.Printf("Running Octopus backfill for %s from %s to %s\n", backfill.UsageType, backfill.PeriodFrom.Format(time.RFC3339), backfill.PeriodTo.Format(time.RFC3339))
	if err := OctopusBackfillTask(db, backfill.PeriodFrom, backfill.PeriodTo, backfill.UsageType); err != nil {
		return fmt.Errorf("Octopus backfill failed: %w", err)
	}
	return nil
}

func initDB() *gorm.DB {
	db, err := gorm.Open(postgres.Open(postgresDSN()), &gorm.Config{})
	if err != nil {
		log.Fatalf("Failed to connect to database: %v", err)
	}

	return db
}

func postgresDSN() string {
	settings := []struct{ key, value string }{
		{"host", envDefault("DB_HOST", "localhost")},
		{"port", envDefault("DB_PORT", "5432")},
		{"user", os.Getenv("DB_USER")},
		{"dbname", os.Getenv("DB_NAME")},
		{"sslmode", envDefault("DB_SSLMODE", "disable")},
		{"password", os.Getenv("DB_PASSWORD")},
	}

	// Leave out any key with no value so the driver applies its usual
	// default: the OS user for user, the user name for dbname, and no
	// password, which is what peer auth over the local socket needs. Every
	// value that is included is quoted, so a space or quote in it cannot end
	// the value early and be read as further settings.
	//
	// TimeZone is the exception. GORM's Postgres driver reads it from the raw
	// DSN with a regexp that knows nothing of quoting, so it must stay
	// unquoted, and it goes first so that text in a configured value cannot
	// be matched ahead of it.
	parts := []string{"TimeZone=UTC"}
	for _, setting := range settings {
		if setting.value == "" {
			continue
		}
		parts = append(parts, setting.key+"="+quoteDSNValue(setting.value))
	}

	return strings.Join(parts, " ")
}

var dsnValueEscaper = strings.NewReplacer(`\`, `\\`, `'`, `\'`)

func quoteDSNValue(value string) string {
	return "'" + dsnValueEscaper.Replace(value) + "'"
}

func envDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
