package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	octopusRequestTimeout = 30 * time.Second
	octopusMaxRetries     = 3
	octopusMaxRetryAfter  = 30 * time.Second
	octopusChunkSize      = 48 * time.Hour
	// Revisit older dates because readings can appear after the first daily pull.
	// Requests stay chunked; widening a single unpaginated request loses data.
	octopusReconcileDays = 14
	// One chunk holds 96 half-hour readings and must fit on a single page,
	// because further pages are not followed. The API allows up to 25000.
	octopusPageSize = 500
	// A full page of readings is well under 100KB.
	octopusMaxBodyBytes = 4 << 20
	// The API key is sent to this host. Octopus is moving its REST API here
	// from api.octopus.energy one endpoint at a time; the old host already
	// answers 410 DOMAIN_MIGRATED for gas consumption.
	octopusAPIHost = "https://api.oegb-kraken.energy"
)

// Response matches the overall JSON structure from the API.
type Response struct {
	Count    int     `json:"count"`
	Next     *string `json:"next"`
	Previous *string `json:"previous"`
	Results  []Usage `json:"results"`
}

// Usage matches the structure of a single consumption data point and is a GORM model.
type Usage struct {
	Consumption   float64   `json:"consumption"`
	IntervalStart time.Time `json:"interval_start" gorm:"primaryKey"`
	IntervalEnd   time.Time `json:"interval_end"`
	UsageType     string    `json:"usage_type" gorm:"primaryKey"`
}

// OctopusAPIResponse retains the source evidence for each completed HTTP
// request.  A successful HTTP response can legitimately contain no readings,
// so this must be recorded separately from the usage rows that are upserted.
type OctopusAPIResponse struct {
	ID             uint      `gorm:"primaryKey"`
	RequestedAt    time.Time `gorm:"not null"`
	UsageType      string    `gorm:"not null"`
	RequestURL     string    `gorm:"not null"`
	StatusCode     int       `gorm:"not null"`
	Body           string    `gorm:"not null"`
	BodySHA256     string    `gorm:"not null"`
	TransportError *string
}

// OctopusMeter identifies the meter to download for one usage type. The
// deployment owns these rows; the program only reads them.
type OctopusMeter struct {
	UsageType    string `gorm:"primaryKey"`
	MeterPoint   string `gorm:"not null"` // MPAN for electricity, MPRN for gas
	SerialNumber string `gorm:"not null"`
}

type octopusHTTPResponse struct {
	statusCode int
	body       []byte
	retryAfter string
}

// Replaced in tests so that retries do not really wait.
var octopusSleep = time.Sleep

var errOctopusAPIKeyMissing = errors.New("OCTOPUS_API_KEY is not set")

func downloadAndStoreUsage(db *gorm.DB, url string, usageType string) error {
	// No request is made without a key, so there is nothing to audit.
	apiKey := os.Getenv("OCTOPUS_API_KEY")
	if apiKey == "" {
		return errOctopusAPIKeyMissing
	}

	response, err := downloadFromOctopus(db, usageType, url, apiKey)
	if err != nil {
		return err
	}

	usageData, err := parseOctopusData(response.body)
	if err != nil {
		return err
	}

	if err := writeUsageToDb(db, usageData.Results, usageType); err != nil {
		return err
	}

	fmt.Printf("Successfully downloaded and processed %s data.\n", usageType)
	return nil
}

func writeAPITransportFailureToDB(db *gorm.DB, usageType, requestURL string, requestErr error) error {
	emptyBodyDigest := sha256.Sum256(nil)
	transportError := requestErr.Error()
	audit := OctopusAPIResponse{
		RequestedAt:    time.Now().UTC(),
		UsageType:      usageType,
		RequestURL:     requestURL,
		StatusCode:     0,
		Body:           "",
		BodySHA256:     fmt.Sprintf("%x", emptyBodyDigest),
		TransportError: &transportError,
	}
	if err := db.Create(&audit).Error; err != nil {
		return fmt.Errorf("recording Octopus %s transport failure: %w", usageType, err)
	}
	log.Printf("Recorded Octopus %s transport failure: %s", usageType, transportError)
	return nil
}

func OctopusElectricityTask(db *gorm.DB) error {
	return downloadRecentUsage(db, "electricity", time.Now())
}

func OctopusGasTask(db *gorm.DB) error {
	return downloadRecentUsage(db, "gas", time.Now())
}

func downloadRecentUsage(db *gorm.DB, usageType string, now time.Time) error {
	periodFrom, periodTo := recentDownloadWindow(now)
	return OctopusBackfillTask(db, periodFrom, periodTo, usageType)
}

func recentDownloadWindow(now time.Time) (time.Time, time.Time) {
	now = now.UTC()
	year, month, day := now.Date()
	periodTo := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	return periodTo.AddDate(0, 0, -octopusReconcileDays), periodTo
}

func OctopusBackfillTask(db *gorm.DB, periodFrom, periodTo time.Time, usageType string) error {
	if !periodFrom.Before(periodTo) {
		return errors.New("backfill period_from must be before period_to")
	}

	runTypes := []string{usageType}
	if usageType == "both" {
		runTypes = []string{"electricity", "gas"}
	}

	// The fuels are served by separate endpoints that can fail separately, so
	// one fuel failing must not stop the other from being downloaded.
	var failures []error
	for _, currentType := range runTypes {
		if err := backfillUsageType(db, periodFrom.UTC(), periodTo.UTC(), currentType); err != nil {
			if len(runTypes) > 1 {
				err = fmt.Errorf("%s: %w", currentType, err)
			}
			failures = append(failures, err)
		}
	}

	return errors.Join(failures...)
}

func backfillUsageType(db *gorm.DB, periodFrom, periodTo time.Time, usageType string) error {
	baseURL, err := octopusBaseURL(db, usageType)
	if err != nil {
		return err
	}

	for windowStart := periodFrom; windowStart.Before(periodTo); windowStart = windowStart.Add(octopusChunkSize) {
		windowEnd := windowStart.Add(octopusChunkSize)
		if windowEnd.After(periodTo) {
			windowEnd = periodTo
		}

		fmt.Printf("Backfilling %s data from %s to %s\n", usageType, windowStart.Format(time.RFC3339), windowEnd.Format(time.RFC3339))
		if err := downloadAndStoreUsage(db, buildOctopusURLForWindow(baseURL, windowStart, windowEnd), usageType); err != nil {
			return err
		}
	}

	return nil
}

func buildOctopusURLForWindow(baseURL string, periodFrom, periodTo time.Time) string {
	periodFrom = periodFrom.UTC()
	periodTo = periodTo.UTC()

	layout := "2006-01-02T15:04:05Z"
	return fmt.Sprintf(
		"%s?page_size=%d&period_from=%s&period_to=%s",
		baseURL,
		octopusPageSize,
		periodFrom.Format(layout),
		periodTo.Format(layout),
	)
}

// downloadFromOctopus requests url, retrying transport errors and retryable
// statuses. It audits every response it receives, and the transport error that
// ends the attempts, so a failed run leaves evidence of what the API returned.
func downloadFromOctopus(db *gorm.DB, usageType, url, apiKey string) (*octopusHTTPResponse, error) {
	fmt.Printf("Retrieving from %s\n", url)

	client := &http.Client{Timeout: octopusRequestTimeout}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		err = fmt.Errorf("creating request: %w", err)
		return nil, errors.Join(err, writeAPITransportFailureToDB(db, usageType, url, err))
	}
	req.SetBasicAuth(apiKey, "")

	for attempt := 1; ; attempt++ {
		response, err := requestOctopus(client, req)
		if response != nil {
			if auditErr := writeAPIResponseToDB(db, usageType, url, response); auditErr != nil {
				return nil, errors.Join(err, auditErr)
			}
		}
		if err == nil {
			return response, nil
		}

		retryable := response == nil || isRetryableOctopusStatus(response.statusCode)
		if !retryable || attempt == octopusMaxRetries {
			if response == nil {
				return nil, errors.Join(err, writeAPITransportFailureToDB(db, usageType, url, err))
			}
			return nil, err
		}

		delay := octopusRetryDelay(attempt, response)
		log.Printf("Octopus request failed on attempt %d/%d, retrying in %s: %v", attempt, octopusMaxRetries, delay, err)
		octopusSleep(delay)
	}
}

// requestOctopus makes one attempt. It returns a response whenever the server
// answered, alongside an error if that answer is not a usable 200.
func requestOctopus(client *http.Client, req *http.Request) (*octopusHTTPResponse, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("making request: %w", err)
	}
	defer resp.Body.Close()

	// Read one byte past the limit so an oversized body can be told apart
	// from one that is exactly at it.
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, octopusMaxBodyBytes+1))
	tooLarge := len(body) > octopusMaxBodyBytes
	if tooLarge {
		body = body[:octopusMaxBodyBytes]
	}
	response := &octopusHTTPResponse{
		statusCode: resp.StatusCode,
		body:       body,
		retryAfter: resp.Header.Get("Retry-After"),
	}
	if readErr != nil {
		return response, fmt.Errorf("reading response body: %w", readErr)
	}
	if tooLarge {
		return response, fmt.Errorf("response body exceeds %d bytes (status code %d)", octopusMaxBodyBytes, resp.StatusCode)
	}

	if resp.StatusCode != http.StatusOK {
		return response, fmt.Errorf("API request failed with status code %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	return response, nil
}

func isRetryableOctopusStatus(statusCode int) bool {
	return statusCode == http.StatusTooManyRequests || statusCode >= 500
}

func octopusRetryDelay(attempt int, response *octopusHTTPResponse) time.Duration {
	delay := time.Duration(attempt) * time.Second
	if response == nil {
		return delay
	}
	if response.statusCode != http.StatusTooManyRequests && response.statusCode != http.StatusServiceUnavailable {
		return delay
	}
	// Only the delay-seconds form is honoured; an HTTP-date falls back to the default.
	seconds, err := strconv.Atoi(strings.TrimSpace(response.retryAfter))
	if err != nil || seconds < 0 {
		return delay
	}
	if seconds > int(octopusMaxRetryAfter/time.Second) {
		return octopusMaxRetryAfter
	}
	return time.Duration(seconds) * time.Second
}

func parseOctopusData(jsonData []byte) (Response, error) {
	var response Response
	if err := json.Unmarshal(jsonData, &response); err != nil {
		return Response{}, fmt.Errorf("parsing JSON: %w", err)
	}
	// An empty results array is a legitimate answer; a body without one is
	// some other shape and must not pass as "no readings".
	if response.Results == nil {
		return Response{}, errors.New("Octopus response has no results")
	}
	if response.Next != nil {
		return Response{}, fmt.Errorf("Octopus response is paginated (%d of %d readings on the first page); refusing to store a partial window", len(response.Results), response.Count)
	}
	return response, nil
}

func writeUsageToDb(db *gorm.DB, usages []Usage, usageType string) error {
	if len(usages) == 0 {
		fmt.Println("No new usage data to save.")
		return nil
	}

	for i := range usages {
		usages[i].UsageType = usageType
	}

	result := db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "interval_start"}, {Name: "usage_type"}},
		DoUpdates: clause.AssignmentColumns([]string{"consumption", "interval_end"}),
	}).Create(&usages)

	if result.Error != nil {
		return fmt.Errorf("writing to database: %w", result.Error)
	}

	fmt.Printf("Successfully saved %d usage records to the database.\n", result.RowsAffected)
	return nil
}

func writeAPIResponseToDB(db *gorm.DB, usageType, requestURL string, response *octopusHTTPResponse) error {
	digest := sha256.Sum256(response.body)
	audit := OctopusAPIResponse{
		RequestedAt: time.Now().UTC(),
		UsageType:   usageType,
		RequestURL:  requestURL,
		StatusCode:  response.statusCode,
		Body:        string(response.body),
		BodySHA256:  fmt.Sprintf("%x", digest),
	}
	if err := db.Create(&audit).Error; err != nil {
		return fmt.Errorf("recording Octopus API response: %w", err)
	}
	log.Printf("Recorded Octopus %s response: status=%d bytes=%d sha256=%s", usageType, response.statusCode, len(response.body), audit.BodySHA256)
	return nil
}

func octopusBaseURL(db *gorm.DB, usageType string) (string, error) {
	var pathPrefix string
	switch usageType {
	case "electricity":
		pathPrefix = "/v1/electricity-meter-points/"
	case "gas":
		pathPrefix = "/v1/gas-meter-points/"
	default:
		return "", fmt.Errorf("unknown usage type: %s", usageType)
	}

	// Find with a slice, because First logs a missing row as an error.
	var meters []OctopusMeter
	if err := db.Where("usage_type = ?", usageType).Limit(1).Find(&meters).Error; err != nil {
		return "", fmt.Errorf("reading the %s meter from the octopus_meters table: %w", usageType, err)
	}
	if len(meters) == 0 {
		return "", fmt.Errorf("no %s row in the octopus_meters table", usageType)
	}
	meterPoint := strings.TrimSpace(meters[0].MeterPoint)
	serialNumber := strings.TrimSpace(meters[0].SerialNumber)
	if meterPoint == "" || serialNumber == "" {
		return "", fmt.Errorf("the %s row in the octopus_meters table has a blank meter_point or serial_number", usageType)
	}

	return octopusAPIHost + pathPrefix + url.PathEscape(meterPoint) + "/meters/" + url.PathEscape(serialNumber) + "/consumption/", nil
}
