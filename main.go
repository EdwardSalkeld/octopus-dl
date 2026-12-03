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

func main() {
	backfillFrom := flag.String("backfill-from", "", "UTC start timestamp for Octopus backfill, e.g. 2026-04-10T00:00:00Z.")
	backfillTo := flag.String("backfill-to", "", "UTC end timestamp for Octopus backfill, e.g. 2026-04-12T00:00:00Z.")
	backfillType := flag.String("backfill-type", "both", "Octopus usage type to backfill: electricity, gas, or both.")
	listenAddr := flag.String("listen-addr", "", "serve a manual-run HTTP endpoint at this address")
	flag.Parse()

	// .env is optional: the systemd unit supplies configuration via the
	// environment, so a missing file is not fatal.
	if err := godotenv.Load(); err != nil {
		log.Printf("No .env file loaded (%v); relying on the environment.", err)
	}

	db := initDB()
	if *listenAddr != "" {
		if *backfillFrom != "" || *backfillTo != "" {
			log.Fatal("-listen-addr cannot be combined with backfill options")
		}
		log.Fatal(serveManualRunEndpoint(*listenAddr, func(backfill *manualBackfillRequest) error {
			return withDownloadLock(db, func(lockedDB *gorm.DB) error {
				if backfill == nil {
					return runDailyDownload(lockedDB)
				}
				return runBackfill(lockedDB, backfill.PeriodFrom, backfill.PeriodTo, backfill.UsageType)
			})
		}))
	}

	if *backfillFrom != "" || *backfillTo != "" {
		if err := withDownloadLock(db, func(lockedDB *gorm.DB) error {
			return runBackfill(lockedDB, *backfillFrom, *backfillTo, *backfillType)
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
	if err := OctopusElectricityTask(db); err != nil {
		return fmt.Errorf("Octopus electricity download failed: %w", err)
	}
	if err := OctopusGasTask(db); err != nil {
		return fmt.Errorf("Octopus gas download failed: %w", err)
	}
	return nil
}

func serveManualRunEndpoint(listenAddr string, run func(*manualBackfillRequest) error) error {
	server := &http.Server{
		Addr:              listenAddr,
		Handler:           manualRunHandler(run),
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Printf("Serving manual Octopus download endpoint on %s", listenAddr)
	return server.ListenAndServe()
}

func manualRunHandler(run func(*manualBackfillRequest) error) http.Handler {
	var running atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /run", func(w http.ResponseWriter, r *http.Request) {
		backfill, err := decodeManualBackfillRequest(w, r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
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

func decodeManualBackfillRequest(w http.ResponseWriter, r *http.Request) (*manualBackfillRequest, error) {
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
		return nil, errors.New("invalid JSON request: body must contain one object")
	}

	if request.PeriodFrom == "" && request.PeriodTo == "" && request.UsageType == "" {
		return nil, nil
	}
	if request.PeriodFrom == "" || request.PeriodTo == "" {
		return nil, errors.New("period_from and period_to must both be provided")
	}

	periodFrom, err := time.Parse(time.RFC3339, request.PeriodFrom)
	if err != nil {
		return nil, fmt.Errorf("invalid period_from: %w", err)
	}
	periodTo, err := time.Parse(time.RFC3339, request.PeriodTo)
	if err != nil {
		return nil, fmt.Errorf("invalid period_to: %w", err)
	}
	if !periodFrom.Before(periodTo) {
		return nil, errors.New("period_from must be before period_to")
	}

	request.UsageType = strings.ToLower(request.UsageType)
	if request.UsageType == "" {
		request.UsageType = "both"
	}
	if request.UsageType != "electricity" && request.UsageType != "gas" && request.UsageType != "both" {
		return nil, errors.New("usage_type must be electricity, gas, or both")
	}
	return &request, nil
}

func runBackfill(db *gorm.DB, backfillFrom, backfillTo, backfillType string) error {
	if backfillFrom == "" || backfillTo == "" {
		return errors.New("both -backfill-from and -backfill-to must be provided")
	}

	periodFrom, err := time.Parse(time.RFC3339, backfillFrom)
	if err != nil {
		return fmt.Errorf("invalid -backfill-from value: %w", err)
	}
	periodTo, err := time.Parse(time.RFC3339, backfillTo)
	if err != nil {
		return fmt.Errorf("invalid -backfill-to value: %w", err)
	}

	usageType := strings.ToLower(backfillType)
	fmt.Printf("Running Octopus backfill for %s from %s to %s\n", usageType, periodFrom.Format(time.RFC3339), periodTo.Format(time.RFC3339))
	if err := OctopusBackfillTask(db, periodFrom, periodTo, usageType); err != nil {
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
