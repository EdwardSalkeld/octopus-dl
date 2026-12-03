package main

import (
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func setDSNEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, key := range []string{"DB_HOST", "DB_PORT", "DB_USER", "DB_NAME", "DB_PASSWORD", "DB_SSLMODE"} {
		t.Setenv(key, env[key])
	}
	// Keep libpq-style fallbacks away from the developer's own environment.
	t.Setenv("PGUSER", "fallback_user")
	t.Setenv("PGDATABASE", "")
	t.Setenv("PGPASSWORD", "")
	t.Setenv("PGPASSFILE", filepath.Join(t.TempDir(), "pgpass"))
	t.Setenv("PGSERVICEFILE", filepath.Join(t.TempDir(), "pg_service.conf"))
}

func TestPostgresDSNRoundTrips(t *testing.T) {
	tests := []struct {
		name         string
		env          map[string]string
		wantHost     string
		wantPort     uint16
		wantUser     string
		wantDatabase string
		wantPassword string
	}{
		{
			name:         "plain values",
			env:          map[string]string{"DB_HOST": "db.example", "DB_PORT": "6543", "DB_USER": "scheduler_writer", "DB_NAME": "scheduler", "DB_PASSWORD": "s3cret"},
			wantHost:     "db.example",
			wantPort:     6543,
			wantUser:     "scheduler_writer",
			wantDatabase: "scheduler",
			wantPassword: "s3cret",
		},
		{
			name:         "password with space",
			env:          map[string]string{"DB_HOST": "db.example", "DB_USER": "octopusdl", "DB_NAME": "scheduler", "DB_PASSWORD": "two words"},
			wantHost:     "db.example",
			wantPort:     5432,
			wantUser:     "octopusdl",
			wantDatabase: "scheduler",
			wantPassword: "two words",
		},
		{
			name:         "password with single quote",
			env:          map[string]string{"DB_HOST": "db.example", "DB_USER": "octopusdl", "DB_NAME": "scheduler", "DB_PASSWORD": "it's"},
			wantHost:     "db.example",
			wantPort:     5432,
			wantUser:     "octopusdl",
			wantDatabase: "scheduler",
			wantPassword: "it's",
		},
		{
			name:         "password with backslash",
			env:          map[string]string{"DB_HOST": "db.example", "DB_USER": "octopusdl", "DB_NAME": "scheduler", "DB_PASSWORD": `back\slash\'`},
			wantHost:     "db.example",
			wantPort:     5432,
			wantUser:     "octopusdl",
			wantDatabase: "scheduler",
			wantPassword: `back\slash\'`,
		},
		{
			name:         "password that looks like more settings",
			env:          map[string]string{"DB_HOST": "db.example", "DB_USER": "octopusdl", "DB_NAME": "scheduler", "DB_PASSWORD": "x sslmode=require host=evil.example"},
			wantHost:     "db.example",
			wantPort:     5432,
			wantUser:     "octopusdl",
			wantDatabase: "scheduler",
			wantPassword: "x sslmode=require host=evil.example",
		},
		{
			name:         "unset user falls back to the driver default",
			env:          map[string]string{"DB_HOST": "db.example", "DB_NAME": "scheduler"},
			wantHost:     "db.example",
			wantPort:     5432,
			wantUser:     "fallback_user",
			wantDatabase: "scheduler",
		},
		{
			name:         "values that look like a time zone setting",
			env:          map[string]string{"DB_HOST": "db.example", "DB_USER": "octopusdl", "DB_NAME": "TimeZone=Mars", "DB_PASSWORD": "x timezone=Mars y"},
			wantHost:     "db.example",
			wantPort:     5432,
			wantUser:     "octopusdl",
			wantDatabase: "TimeZone=Mars",
			wantPassword: "x timezone=Mars y",
		},
		{
			name:         "unix socket directory host",
			env:          map[string]string{"DB_HOST": "/run/postgresql", "DB_USER": "octopusdl", "DB_NAME": "scheduler"},
			wantHost:     "/run/postgresql",
			wantPort:     5432,
			wantUser:     "octopusdl",
			wantDatabase: "scheduler",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			setDSNEnv(t, test.env)

			dsn := postgresDSN()
			config, err := pgconn.ParseConfig(dsn)
			if err != nil {
				t.Fatalf("ParseConfig(%q): %v", dsn, err)
			}
			if config.Host != test.wantHost || config.Port != test.wantPort {
				t.Errorf("host:port = %s:%d, want %s:%d (dsn %q)", config.Host, config.Port, test.wantHost, test.wantPort, dsn)
			}
			if config.User != test.wantUser {
				t.Errorf("user = %q, want %q (dsn %q)", config.User, test.wantUser, dsn)
			}
			if config.Database != test.wantDatabase {
				t.Errorf("database = %q, want %q (dsn %q)", config.Database, test.wantDatabase, dsn)
			}
			if config.Password != test.wantPassword {
				t.Errorf("password = %q, want %q (dsn %q)", config.Password, test.wantPassword, dsn)
			}
			if config.TLSConfig != nil {
				t.Errorf("expected sslmode=disable to leave TLS off (dsn %q)", dsn)
			}
			if got := config.RuntimeParams["TimeZone"]; got != "UTC" {
				t.Errorf("TimeZone = %q, want UTC (dsn %q)", got, dsn)
			}
			// GORM's Postgres driver takes the first TimeZone=... it finds in
			// the raw DSN, up to the next space, quotes and all.
			if !strings.HasPrefix(dsn, "TimeZone=UTC ") {
				t.Errorf("expected the DSN to start with an unquoted TimeZone=UTC, got %q", dsn)
			}
		})
	}
}

func TestPostgresDSNOmitsEmptyValues(t *testing.T) {
	setDSNEnv(t, map[string]string{"DB_HOST": "/run/postgresql"})

	dsn := postgresDSN()
	for _, key := range []string{"user=", "dbname=", "password="} {
		if strings.Contains(dsn, key) {
			t.Errorf("expected no %s field when its variable is empty, got %q", key, dsn)
		}
	}
}

func TestManualRunEndpoint(t *testing.T) {
	var calls int
	server := httptest.NewServer(manualRunHandler(func(backfill *backfillRequest) error {
		if backfill != nil {
			t.Fatalf("expected daily download, got backfill %#v", backfill)
		}
		calls++
		return nil
	}))
	defer server.Close()

	response, err := http.Post(server.URL+"/run", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /run: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || calls != 1 {
		t.Fatalf("unexpected manual run response: status=%d calls=%d", response.StatusCode, calls)
	}

	response, err = http.Get(server.URL + "/run")
	if err != nil {
		t.Fatalf("GET /run: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /run status=%d, want %d", response.StatusCode, http.StatusMethodNotAllowed)
	}
}

func TestManualRunEndpointBackfill(t *testing.T) {
	var received *backfillRequest
	server := httptest.NewServer(manualRunHandler(func(backfill *backfillRequest) error {
		received = backfill
		return nil
	}))
	defer server.Close()

	response, err := http.Post(server.URL+"/run", "application/json", strings.NewReader(`{"period_from":"2026-08-24T00:00:00Z","period_to":"2026-08-31T00:00:00Z","usage_type":"GAS"}`))
	if err != nil {
		t.Fatalf("POST /run: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("POST /run status=%d, want %d", response.StatusCode, http.StatusOK)
	}
	wantFrom := time.Date(2026, 8, 24, 0, 0, 0, 0, time.UTC)
	wantTo := time.Date(2026, 8, 31, 0, 0, 0, 0, time.UTC)
	if received == nil || !received.PeriodFrom.Equal(wantFrom) || !received.PeriodTo.Equal(wantTo) || received.UsageType != "gas" {
		t.Fatalf("unexpected backfill request: %#v", received)
	}
}

func TestManualRunEndpointRejectsInvalidBackfill(t *testing.T) {
	called := false
	server := httptest.NewServer(manualRunHandler(func(*backfillRequest) error {
		called = true
		return nil
	}))
	defer server.Close()

	response, err := http.Post(server.URL+"/run", "application/json", strings.NewReader(`{"period_from":"2026-08-31T00:00:00Z","period_to":"2026-08-24T00:00:00Z"}`))
	if err != nil {
		t.Fatalf("POST /run: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusBadRequest || called {
		t.Fatalf("unexpected invalid backfill response: status=%d called=%t", response.StatusCode, called)
	}
}

func TestManualRunEndpointRejectsUnknownFields(t *testing.T) {
	called := false
	server := httptest.NewServer(manualRunHandler(func(*backfillRequest) error {
		called = true
		return nil
	}))
	defer server.Close()

	response, err := http.Post(server.URL+"/run", "application/json", strings.NewReader(`{"unknown":true}`))
	if err != nil {
		t.Fatalf("POST /run: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusBadRequest || called {
		t.Fatalf("unexpected unknown-field response: status=%d called=%t", response.StatusCode, called)
	}
}

func TestManualRunEndpointBackfillErrorMessages(t *testing.T) {
	server := httptest.NewServer(manualRunHandler(func(*backfillRequest) error {
		t.Error("run must not be called for an invalid request")
		return nil
	}))
	defer server.Close()

	tests := []struct {
		name string
		body string
		want string
	}{
		{"missing bound", `{"period_from":"2026-08-24T00:00:00Z"}`, "period_from and period_to must both be provided"},
		{"usage type alone", `{"usage_type":"gas"}`, "period_from and period_to must both be provided"},
		{"bad from", `{"period_from":"yesterday","period_to":"2026-08-31T00:00:00Z"}`, "invalid period_from:"},
		{"bad to", `{"period_from":"2026-08-24T00:00:00Z","period_to":"2026-08-31"}`, "invalid period_to:"},
		{"reversed", `{"period_from":"2026-08-31T00:00:00Z","period_to":"2026-08-24T00:00:00Z"}`, "period_from must be before period_to"},
		{"bad usage type", `{"period_from":"2026-08-24T00:00:00Z","period_to":"2026-08-31T00:00:00Z","usage_type":"water"}`, "usage_type must be electricity, gas, or both"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response, err := http.Post(server.URL+"/run", "application/json", strings.NewReader(test.body))
			if err != nil {
				t.Fatalf("POST /run: %v", err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatalf("reading response: %v", err)
			}
			if response.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), test.want) {
				t.Fatalf("status=%d body=%q, want 400 containing %q", response.StatusCode, body, test.want)
			}
		})
	}
}

func TestParseBackfillRequestNamesFlags(t *testing.T) {
	tests := []struct {
		name                string
		from, to, usageType string
		want                string
	}{
		{"missing to", "2026-04-10T00:00:00Z", "", "both", "-backfill-from and -backfill-to must both be provided"},
		{"bad from", "2026-04-10", "2026-04-12T00:00:00Z", "both", "invalid -backfill-from:"},
		{"bad to", "2026-04-10T00:00:00Z", "tomorrow", "both", "invalid -backfill-to:"},
		{"reversed", "2026-04-12T00:00:00Z", "2026-04-10T00:00:00Z", "both", "-backfill-from must be before -backfill-to"},
		{"equal", "2026-04-10T00:00:00Z", "2026-04-10T00:00:00Z", "both", "-backfill-from must be before -backfill-to"},
		{"bad usage type", "2026-04-10T00:00:00Z", "2026-04-12T00:00:00Z", "electric", "-backfill-type must be electricity, gas, or both"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseBackfillRequest(test.from, test.to, test.usageType, flagBackfillFields)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want one containing %q", err, test.want)
			}
		})
	}
}

func TestParseBackfillRequestNormalises(t *testing.T) {
	backfill, err := parseBackfillRequest("2026-04-10T00:00:00+01:00", "2026-04-12T00:00:00Z", "Electricity", flagBackfillFields)
	if err != nil {
		t.Fatalf("parseBackfillRequest: %v", err)
	}
	if !backfill.PeriodFrom.Equal(time.Date(2026, 4, 9, 23, 0, 0, 0, time.UTC)) || backfill.UsageType != "electricity" {
		t.Fatalf("unexpected backfill: %#v", backfill)
	}

	backfill, err = parseBackfillRequest("2026-04-10T00:00:00Z", "2026-04-12T00:00:00Z", "", jsonBackfillFields)
	if err != nil {
		t.Fatalf("parseBackfillRequest: %v", err)
	}
	if backfill.UsageType != "both" {
		t.Fatalf("usage type = %q, want both", backfill.UsageType)
	}
}

func TestParseFlags(t *testing.T) {
	config, err := parseFlags(nil, io.Discard)
	if err != nil || config.listenAddr != "" || config.backfill != nil {
		t.Fatalf("no arguments: config=%#v err=%v, want a plain daily run", config, err)
	}

	config, err = parseFlags([]string{"-listen-addr", "127.0.0.1:8790"}, io.Discard)
	if err != nil || config.listenAddr != "127.0.0.1:8790" || config.backfill != nil {
		t.Fatalf("-listen-addr: config=%#v err=%v", config, err)
	}

	config, err = parseFlags([]string{"-backfill-from", "2026-04-10T00:00:00Z", "-backfill-to", "2026-04-12T00:00:00Z"}, io.Discard)
	if err != nil || config.backfill == nil || config.backfill.UsageType != "both" {
		t.Fatalf("backfill without a type: config=%#v err=%v", config, err)
	}

	config, err = parseFlags([]string{"-backfill-from=2026-04-10T00:00:00Z", "-backfill-to=2026-04-12T00:00:00Z", "-backfill-type=GAS"}, io.Discard)
	if err != nil || config.backfill == nil {
		t.Fatalf("backfill with a type: config=%#v err=%v", config, err)
	}
	wantFrom := time.Date(2026, 4, 10, 0, 0, 0, 0, time.UTC)
	wantTo := time.Date(2026, 4, 12, 0, 0, 0, 0, time.UTC)
	if !config.backfill.PeriodFrom.Equal(wantFrom) || !config.backfill.PeriodTo.Equal(wantTo) || config.backfill.UsageType != "gas" {
		t.Fatalf("unexpected backfill: %#v", config.backfill)
	}
}

func TestParseFlagsRejectsInvalidCombinations(t *testing.T) {
	const from, to = "2026-04-10T00:00:00Z", "2026-04-12T00:00:00Z"
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"type without bounds", []string{"-backfill-type", "gas"}, "-backfill-type requires both -backfill-from and -backfill-to"},
		{"default type given without bounds", []string{"-backfill-type", "both"}, "-backfill-type requires both -backfill-from and -backfill-to"},
		{"type with one bound", []string{"-backfill-type", "gas", "-backfill-from", from}, "-backfill-from and -backfill-to must both be provided"},
		{"only from", []string{"-backfill-from", from}, "-backfill-from and -backfill-to must both be provided"},
		{"only to", []string{"-backfill-to", to}, "-backfill-from and -backfill-to must both be provided"},
		{"mistyped type", []string{"-backfill-from", from, "-backfill-to", to, "-backfill-type", "electric"}, "-backfill-type must be electricity, gas, or both"},
		{"reversed bounds", []string{"-backfill-from", to, "-backfill-to", from}, "-backfill-from must be before -backfill-to"},
		{"date without time", []string{"-backfill-from", "2026-04-10", "-backfill-to", to}, "invalid -backfill-from:"},
		{"listen with bounds", []string{"-listen-addr", "127.0.0.1:8790", "-backfill-from", from, "-backfill-to", to}, "-listen-addr cannot be combined"},
		{"listen with type", []string{"-listen-addr", "127.0.0.1:8790", "-backfill-type", "gas"}, "-listen-addr cannot be combined"},
		{"unknown flag", []string{"-backfil-from", from}, "flag provided but not defined"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var usage strings.Builder
			config, err := parseFlags(test.args, &usage)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want one containing %q (config %#v)", err, test.want, config)
			}
			if usage.Len() != 0 {
				t.Errorf("expected the error to be left to the caller, got output %q", usage.String())
			}
		})
	}
}

func TestParseFlagsHelp(t *testing.T) {
	var usage strings.Builder
	_, err := parseFlags([]string{"-h"}, &usage)
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("error = %v, want flag.ErrHelp", err)
	}
	for _, want := range []string{"RFC3339", "Requires both -backfill-from and -backfill-to", "unauthenticated", "127.0.0.1:8790"} {
		if !strings.Contains(usage.String(), want) {
			t.Errorf("usage text does not mention %q:\n%s", want, usage.String())
		}
	}
}

func TestManualRunEndpointRejectsOversizedBody(t *testing.T) {
	handler := manualRunHandler(func(*backfillRequest) error {
		t.Error("run must not be called for an oversized request")
		return nil
	})

	padding := strings.Repeat(" ", 9<<10)
	bodies := map[string]string{
		"oversized value":         `{"usage_type":"` + strings.Repeat("a", 9<<10) + `"}`,
		"padding after an object": `{"period_from":"2026-08-24T00:00:00Z","period_to":"2026-08-31T00:00:00Z"}` + padding,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			// Served in memory: over a real connection the server pauses for
			// half a second before closing after an oversized body.
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/run", strings.NewReader(body)))
			if response.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("status=%d, want %d", response.Code, http.StatusRequestEntityTooLarge)
			}
		})
	}
}

func TestManualRunEndpointRejectsTrailingData(t *testing.T) {
	server := httptest.NewServer(manualRunHandler(func(*backfillRequest) error {
		t.Error("run must not be called when the body holds more than one object")
		return nil
	}))
	defer server.Close()

	response, err := http.Post(server.URL+"/run", "application/json", strings.NewReader(`{} {}`))
	if err != nil {
		t.Fatalf("POST /run: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("status=%d, want %d", response.StatusCode, http.StatusBadRequest)
	}
}

func TestManualRunServerTimeouts(t *testing.T) {
	server := newManualRunServer("127.0.0.1:0", func(*backfillRequest) error { return nil })
	if server.ReadHeaderTimeout <= 0 || server.ReadTimeout <= 0 {
		t.Errorf("expected read timeouts to be set, got header=%s read=%s", server.ReadHeaderTimeout, server.ReadTimeout)
	}
	// A run is synchronous and long, so a write deadline would cut it off.
	if server.WriteTimeout != 0 {
		t.Errorf("WriteTimeout = %s, want none", server.WriteTimeout)
	}
}
