package main

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestBuildOctopusURLForWindow(t *testing.T) {
	baseURL := "https://api.oegb-kraken.energy/v1/electricity-meter-points/1234567890123/meters/00A0000000/consumption/"
	periodFrom := time.Date(2026, time.April, 10, 0, 0, 0, 0, time.UTC)
	periodTo := periodFrom.Add(48 * time.Hour)

	got := buildOctopusURLForWindow(baseURL, periodFrom, periodTo)
	expected := baseURL + "?page_size=500&period_from=2026-04-10T00:00:00Z&period_to=2026-04-12T00:00:00Z"

	if got != expected {
		t.Fatalf("Expected %s, got %s", expected, got)
	}
}

// The API key is sent to whatever host these URLs name, so a change of host
// has to be made here on purpose as well.
func TestOctopusBaseURLIsBuiltFromTheMeterRow(t *testing.T) {
	db := reconciliationDB(t)
	want := map[string]string{
		"electricity": "https://api.oegb-kraken.energy/v1/electricity-meter-points/1234567890123/meters/00A0000000/consumption/",
		"gas":         "https://api.oegb-kraken.energy/v1/gas-meter-points/1234567890/meters/00G0000000/consumption/",
	}
	for usageType, expected := range want {
		got, err := octopusBaseURL(db, usageType)
		if err != nil {
			t.Fatalf("octopusBaseURL(%q) returned error: %v", usageType, err)
		}
		if got != expected {
			t.Errorf("%s base URL is %s, want %s", usageType, got, expected)
		}
	}
}

func TestOctopusBaseURLEscapesMeterValues(t *testing.T) {
	db := reconciliationDB(t)
	setMeter(t, db, "gas", " 12/34 ", "A B?c")

	got, err := octopusBaseURL(db, "gas")
	if err != nil {
		t.Fatal(err)
	}
	expected := "https://api.oegb-kraken.energy/v1/gas-meter-points/12%2F34/meters/A%20B%3Fc/consumption/"
	if got != expected {
		t.Fatalf("got %s, want %s", got, expected)
	}
}

func TestOctopusBaseURLRejectsUnusableMeters(t *testing.T) {
	cases := map[string]func(*testing.T, *gorm.DB){
		"missing row": func(t *testing.T, db *gorm.DB) {
			if err := db.Delete(&OctopusMeter{UsageType: "gas"}).Error; err != nil {
				t.Fatal(err)
			}
		},
		"missing table": func(t *testing.T, db *gorm.DB) {
			if err := db.Migrator().DropTable(&OctopusMeter{}); err != nil {
				t.Fatal(err)
			}
		},
		"blank meter point":   func(t *testing.T, db *gorm.DB) { setMeter(t, db, "gas", " ", "00G0000000") },
		"blank serial number": func(t *testing.T, db *gorm.DB) { setMeter(t, db, "gas", "1234567890", "") },
	}
	for name, breakMeter := range cases {
		t.Run(name, func(t *testing.T) {
			db := reconciliationDB(t)
			breakMeter(t, db)

			got, err := octopusBaseURL(db, "gas")
			if err == nil {
				t.Fatalf("got URL %s, want an error", got)
			}
			if !strings.Contains(err.Error(), "gas") || !strings.Contains(err.Error(), "octopus_meters") {
				t.Errorf("error should name the usage type and the table: %v", err)
			}
		})
	}
}

func TestOctopusBaseURLRejectsUnknownUsageType(t *testing.T) {
	if _, err := octopusBaseURL(reconciliationDB(t), "water"); err == nil {
		t.Fatal("unknown usage type accepted")
	}
}

func TestParseOctopusData(t *testing.T) {
	jsonData := `{"count":2,"next":null,"previous":null,"results":[{"consumption":0.123,"interval_start":"2025-09-16T01:00:00+01:00","interval_end":"2025-09-16T01:30:00+01:00"},{"consumption":0.119,"interval_start":"2025-09-16T00:30:00+01:00","interval_end":"2025-09-16T01:00:00+01:00"}]}`

	data, err := parseOctopusData([]byte(jsonData))
	if err != nil {
		t.Fatalf("parseOctopusData returned error: %v", err)
	}

	if data.Count != 2 {
		t.Errorf("Expected count to be 2, but got %d", data.Count)
	}

	if len(data.Results) != 2 {
		t.Errorf("Expected 2 results, but got %d", len(data.Results))
	}

	if data.Results[0].Consumption != 0.123 {
		t.Errorf("Expected first result consumption to be 0.123, but got %f", data.Results[0].Consumption)
	}

	if reflect.TypeOf(data.Results[0].IntervalStart).Kind() != reflect.Struct {
		t.Errorf("Expected IntervalStart to be a time.Time struct, but got %s", reflect.TypeOf(data.Results[0].IntervalStart).Kind())
	}

	expectedTime, _ := time.Parse(time.RFC3339, "2025-09-16T01:00:00+01:00")
	if !data.Results[0].IntervalStart.Equal(expectedTime) {
		t.Errorf("Expected IntervalStart to be %v, but got %v", expectedTime, data.Results[0].IntervalStart)
	}
}

func TestChunkFitsOnOnePage(t *testing.T) {
	readingsPerChunk := int(octopusChunkSize / (30 * time.Minute))
	if octopusPageSize <= readingsPerChunk {
		t.Fatalf("page size %d does not exceed the %d readings in one chunk", octopusPageSize, readingsPerChunk)
	}
}

func TestParseOctopusDataRejectsTruncatedOrUnexpectedBodies(t *testing.T) {
	cases := map[string]string{
		"further page":   `{"count":200,"next":"https://api.oegb-kraken.energy/v1/x/?page=2","previous":null,"results":[{"consumption":0.1,"interval_start":"2025-09-16T01:00:00+01:00","interval_end":"2025-09-16T01:30:00+01:00"}]}`,
		"no results key": `{"detail":"something else"}`,
		"null results":   `{"count":0,"next":null,"previous":null,"results":null}`,
		"empty object":   `{}`,
		"not JSON":       `<html>maintenance</html>`,
	}
	for name, body := range cases {
		if _, err := parseOctopusData([]byte(body)); err == nil {
			t.Errorf("%s: accepted %s", name, body)
		}
	}
}

func TestParseOctopusDataAcceptsEmptyResults(t *testing.T) {
	data, err := parseOctopusData([]byte(`{"count":0,"next":null,"previous":null,"results":[]}`))
	if err != nil {
		t.Fatalf("empty results rejected: %v", err)
	}
	if len(data.Results) != 0 {
		t.Fatalf("got %d results, want none", len(data.Results))
	}
}

func TestWriteUsageToDb_OnConflict(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file::memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to connect database: %v", err)
	}

	db.AutoMigrate(&Usage{})

	usage1 := []Usage{{
		Consumption:   0.123,
		IntervalStart: time.Now(),
		IntervalEnd:   time.Now().Add(30 * time.Minute),
	}}

	if err := writeUsageToDb(db, usage1, "electricity"); err != nil {
		t.Fatalf("writeUsageToDb returned error: %v", err)
	}

	usage2 := []Usage{{
		Consumption:   0.456,
		IntervalStart: usage1[0].IntervalStart,
		IntervalEnd:   usage1[0].IntervalEnd,
	}}

	if err := writeUsageToDb(db, usage2, "electricity"); err != nil {
		t.Fatalf("writeUsageToDb returned error: %v", err)
	}

	var usages []Usage
	db.Find(&usages)
	if len(usages) != 1 {
		t.Errorf("Expected 1 usage record, but got %d", len(usages))
	}

	if usages[0].Consumption != 0.456 {
		t.Errorf("Expected consumption to be 0.456, but got %f", usages[0].Consumption)
	}

	usage3 := []Usage{{
		Consumption:   0.789,
		IntervalStart: usage1[0].IntervalStart,
		IntervalEnd:   usage1[0].IntervalEnd,
	}}

	if err := writeUsageToDb(db, usage3, "gas"); err != nil {
		t.Fatalf("writeUsageToDb returned error: %v", err)
	}

	db.Find(&usages)
	if len(usages) != 2 {
		t.Errorf("Expected 2 usage records, but got %d", len(usages))
	}
}

func TestWriteAPIResponseToDB(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file::memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to connect database: %v", err)
	}
	db.AutoMigrate(&OctopusAPIResponse{})

	response := &octopusHTTPResponse{
		statusCode: 200,
		body:       []byte(`{"count":0,"next":null,"previous":null,"results":[]}`),
	}
	if err := writeAPIResponseToDB(db, "electricity", "https://example.test/consumption/", response); err != nil {
		t.Fatalf("writeAPIResponseToDB returned error: %v", err)
	}

	var audit OctopusAPIResponse
	if err := db.First(&audit).Error; err != nil {
		t.Fatalf("reading API response audit: %v", err)
	}
	if audit.StatusCode != 200 || audit.Body != string(response.body) || audit.BodySHA256 == "" {
		t.Errorf("unexpected response audit: %#v", audit)
	}
}
