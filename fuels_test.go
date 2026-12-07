package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// failFuel answers 404 for one fuel's endpoint and an empty page for the other,
// and counts the requests each fuel received.
func failFuel(t *testing.T, failing string) map[string]int {
	t.Helper()
	t.Setenv("OCTOPUS_API_KEY", "test-key")
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	emptyPage, err := json.Marshal(Response{Results: []Usage{}})
	if err != nil {
		t.Fatal(err)
	}
	requests := map[string]int{}
	http.DefaultTransport = testRoundTripper(func(request *http.Request) (*http.Response, error) {
		fuel := "gas"
		if strings.Contains(request.URL.Path, "electricity-meter-points") {
			fuel = "electricity"
		}
		requests[fuel]++
		status, body := 200, string(emptyPage)
		if fuel == failing {
			status, body = 404, "not found"
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	return requests
}

func TestBackfillBothRunsGasWhenElectricityFails(t *testing.T) {
	db := reconciliationDB(t)
	requests := failFuel(t, "electricity")
	from := time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC)

	err := OctopusBackfillTask(db, from, from.Add(96*time.Hour), "both")
	if err == nil {
		t.Fatal("failed electricity backfill was reported as success")
	}
	if !strings.Contains(err.Error(), "electricity") || strings.Contains(err.Error(), "gas") {
		t.Fatalf("error should name only the failed fuel: %v", err)
	}
	if requests["electricity"] != 1 {
		t.Fatalf("electricity kept requesting after its failed chunk: %d requests", requests["electricity"])
	}
	if requests["gas"] != 2 {
		t.Fatalf("gas made %d requests, want both of its chunks", requests["gas"])
	}
}

func TestBackfillBothReportsEveryFailedFuel(t *testing.T) {
	db := reconciliationDB(t)
	t.Setenv("OCTOPUS_API_KEY", "test-key")
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = testRoundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 404, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("not found"))}, nil
	})
	from := time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC)

	err := OctopusBackfillTask(db, from, from.Add(48*time.Hour), "both")
	if err == nil || !strings.Contains(err.Error(), "electricity") || !strings.Contains(err.Error(), "gas") {
		t.Fatalf("error should name both failed fuels: %v", err)
	}
}

func TestDailyDownloadRunsGasWhenElectricityFails(t *testing.T) {
	db := reconciliationDB(t)
	requests := failFuel(t, "electricity")

	err := runDailyDownload(db)
	if err == nil || !strings.Contains(err.Error(), "Octopus electricity download failed") {
		t.Fatalf("electricity failure not reported: %v", err)
	}
	if strings.Contains(err.Error(), "gas") {
		t.Fatalf("gas reported as failed: %v", err)
	}
	if requests["gas"] != octopusReconcileDays/2 {
		t.Fatalf("gas made %d requests, want %d", requests["gas"], octopusReconcileDays/2)
	}
}

func TestDailyDownloadRunsElectricityWhenGasFails(t *testing.T) {
	db := reconciliationDB(t)
	requests := failFuel(t, "gas")

	err := runDailyDownload(db)
	if err == nil || !strings.Contains(err.Error(), "Octopus gas download failed") {
		t.Fatalf("gas failure not reported: %v", err)
	}
	if requests["electricity"] != octopusReconcileDays/2 || requests["gas"] != 1 {
		t.Fatalf("unexpected requests %v", requests)
	}
}

func TestDailyDownloadRunsElectricityWhenGasMeterIsMissing(t *testing.T) {
	db := reconciliationDB(t)
	requests := failFuel(t, "")
	if err := db.Delete(&OctopusMeter{UsageType: "gas"}).Error; err != nil {
		t.Fatal(err)
	}

	err := runDailyDownload(db)
	if err == nil || !strings.Contains(err.Error(), "Octopus gas download failed") || !strings.Contains(err.Error(), "octopus_meters") {
		t.Fatalf("missing gas meter not reported: %v", err)
	}
	if strings.Contains(err.Error(), "electricity") {
		t.Fatalf("electricity reported as failed: %v", err)
	}
	if requests["electricity"] != octopusReconcileDays/2 || requests["gas"] != 0 {
		t.Fatalf("unexpected requests %v", requests)
	}
}

func TestBackfillBothRunsGasWhenElectricityMeterIsMissing(t *testing.T) {
	db := reconciliationDB(t)
	requests := failFuel(t, "")
	if err := db.Delete(&OctopusMeter{UsageType: "electricity"}).Error; err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC)

	err := OctopusBackfillTask(db, from, from.Add(96*time.Hour), "both")
	if err == nil || !strings.Contains(err.Error(), "electricity") || strings.Contains(err.Error(), "gas") {
		t.Fatalf("error should name only the fuel with no meter: %v", err)
	}
	if requests["electricity"] != 0 || requests["gas"] != 2 {
		t.Fatalf("unexpected requests %v", requests)
	}
}
