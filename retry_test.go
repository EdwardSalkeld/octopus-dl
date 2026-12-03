package main

import (
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

type scriptedReply struct {
	status     int
	body       string
	retryAfter string
	err        error
}

type trackedBody struct {
	io.Reader
	closed *int
}

func (b trackedBody) Close() error {
	*b.closed++
	return nil
}

// scriptOctopus answers successive requests with the given replies and
// returns counters for the requests made and the response bodies closed.
func scriptOctopus(t *testing.T, replies ...scriptedReply) (requests, closed *int) {
	t.Helper()
	t.Setenv("OCTOPUS_API_KEY", "test-key")
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	requests, closed = new(int), new(int)
	http.DefaultTransport = testRoundTripper(func(request *http.Request) (*http.Response, error) {
		if *requests >= len(replies) {
			t.Fatalf("unexpected request %d to %s", *requests+1, request.URL)
		}
		reply := replies[*requests]
		*requests++
		if reply.err != nil {
			return nil, reply.err
		}
		header := make(http.Header)
		if reply.retryAfter != "" {
			header.Set("Retry-After", reply.retryAfter)
		}
		return &http.Response{StatusCode: reply.status, Header: header, Body: trackedBody{strings.NewReader(reply.body), closed}}, nil
	})
	return requests, closed
}

const (
	testConsumptionURL = "https://example.test/consumption/"
	onePageBody        = `{"count":1,"next":null,"previous":null,"results":[{"consumption":0.5,"interval_start":"2026-11-01T00:00:00Z","interval_end":"2026-11-01T00:30:00Z"}]}`
)

func TestRetryableStatusesAreRetriedAndEveryAttemptIsAudited(t *testing.T) {
	db := reconciliationDB(t)
	delays := stubOctopusSleep(t)
	requests, closed := scriptOctopus(t,
		scriptedReply{status: 500, body: "boom"},
		scriptedReply{status: 429, body: "slow down"},
		scriptedReply{status: 200, body: onePageBody},
	)

	if err := downloadAndStoreUsage(db, testConsumptionURL, "electricity"); err != nil {
		t.Fatalf("download failed despite a successful final attempt: %v", err)
	}
	if *requests != 3 || *closed != 3 {
		t.Fatalf("made %d requests and closed %d bodies, want 3 of each", *requests, *closed)
	}
	if want := []time.Duration{time.Second, 2 * time.Second}; !reflect.DeepEqual(*delays, want) {
		t.Fatalf("backed off for %v, want %v", *delays, want)
	}
	var audits []OctopusAPIResponse
	if err := db.Order("id").Find(&audits).Error; err != nil {
		t.Fatal(err)
	}
	statuses := []int{}
	for _, audit := range audits {
		statuses = append(statuses, audit.StatusCode)
	}
	if want := []int{500, 429, 200}; !reflect.DeepEqual(statuses, want) {
		t.Fatalf("audited statuses %v, want %v", statuses, want)
	}
	var stored int64
	db.Model(&Usage{}).Count(&stored)
	if stored != 1 {
		t.Fatalf("stored %d readings, want 1", stored)
	}
}

func TestRetriesStopAtTheBudget(t *testing.T) {
	db := reconciliationDB(t)
	delays := stubOctopusSleep(t)
	replies := make([]scriptedReply, octopusMaxRetries)
	for i := range replies {
		replies[i] = scriptedReply{status: 502, body: "bad gateway"}
	}
	requests, closed := scriptOctopus(t, replies...)

	err := downloadAndStoreUsage(db, testConsumptionURL, "gas")
	if err == nil || !strings.Contains(err.Error(), "status code 502") {
		t.Fatalf("got %v, want the 502 failure", err)
	}
	if *requests != octopusMaxRetries || *closed != octopusMaxRetries {
		t.Fatalf("made %d requests and closed %d bodies, want %d", *requests, *closed, octopusMaxRetries)
	}
	if len(*delays) != octopusMaxRetries-1 {
		t.Fatalf("slept %d times, want none after the final attempt", len(*delays))
	}
	var audits int64
	db.Model(&OctopusAPIResponse{}).Where("status_code = ?", 502).Count(&audits)
	if audits != int64(octopusMaxRetries) {
		t.Fatalf("audited %d responses, want %d", audits, octopusMaxRetries)
	}
}

func TestOtherClientErrorsFailWithoutRetry(t *testing.T) {
	for _, status := range []int{400, 401, 404, 410} {
		db := reconciliationDB(t)
		delays := stubOctopusSleep(t)
		requests, closed := scriptOctopus(t, scriptedReply{status: status, body: "nope", retryAfter: "5"})

		if err := downloadAndStoreUsage(db, testConsumptionURL, "electricity"); err == nil {
			t.Fatalf("status %d was reported as success", status)
		}
		if *requests != 1 || *closed != 1 || len(*delays) != 0 {
			t.Fatalf("status %d: %d requests, %d bodies closed, %d sleeps; want a single attempt", status, *requests, *closed, len(*delays))
		}
		var audits int64
		db.Model(&OctopusAPIResponse{}).Where("status_code = ?", status).Count(&audits)
		if audits != 1 {
			t.Fatalf("status %d audited %d times, want 1", status, audits)
		}
	}
}

func TestTransportErrorsAreRetriedAndOnlyTheFinalOneIsAudited(t *testing.T) {
	db := reconciliationDB(t)
	stubOctopusSleep(t)
	replies := make([]scriptedReply, octopusMaxRetries)
	for i := range replies {
		replies[i] = scriptedReply{err: errors.New("connection refused")}
	}
	requests, _ := scriptOctopus(t, replies...)

	err := downloadAndStoreUsage(db, testConsumptionURL, "electricity")
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("got %v, want the transport failure", err)
	}
	if *requests != octopusMaxRetries {
		t.Fatalf("made %d requests, want %d", *requests, octopusMaxRetries)
	}
	var audits []OctopusAPIResponse
	if err := db.Find(&audits).Error; err != nil {
		t.Fatal(err)
	}
	if len(audits) != 1 || audits[0].StatusCode != 0 || audits[0].TransportError == nil {
		t.Fatalf("want one transport failure audit row, got %#v", audits)
	}
}

func TestTransportErrorThenResponseAuditsOnlyTheResponse(t *testing.T) {
	db := reconciliationDB(t)
	stubOctopusSleep(t)
	scriptOctopus(t,
		scriptedReply{err: errors.New("connection reset")},
		scriptedReply{status: 200, body: onePageBody},
	)

	if err := downloadAndStoreUsage(db, testConsumptionURL, "electricity"); err != nil {
		t.Fatal(err)
	}
	var audits []OctopusAPIResponse
	if err := db.Find(&audits).Error; err != nil {
		t.Fatal(err)
	}
	if len(audits) != 1 || audits[0].StatusCode != 200 || audits[0].TransportError != nil {
		t.Fatalf("want one audit row for the 200, got %#v", audits)
	}
}

func TestRetryAfterIsHonouredAndCapped(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		retryAfter string
		want       time.Duration
	}{
		{"429 with seconds", 429, "7", 7 * time.Second},
		{"503 with seconds", 503, "12", 12 * time.Second},
		{"zero", 429, "0", 0},
		{"over the cap", 429, "3600", octopusMaxRetryAfter},
		{"overflowing", 429, "99999999999999999999", time.Second},
		{"negative", 429, "-5", time.Second},
		{"HTTP date", 503, "Wed, 21 Oct 2026 07:28:00 GMT", time.Second},
		{"absent", 429, "", time.Second},
		{"ignored on other 5xx", 500, "20", time.Second},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db := reconciliationDB(t)
			delays := stubOctopusSleep(t)
			scriptOctopus(t,
				scriptedReply{status: c.status, body: "wait", retryAfter: c.retryAfter},
				scriptedReply{status: 200, body: onePageBody},
			)

			if err := downloadAndStoreUsage(db, testConsumptionURL, "electricity"); err != nil {
				t.Fatal(err)
			}
			if want := []time.Duration{c.want}; !reflect.DeepEqual(*delays, want) {
				t.Fatalf("waited %v, want %v", *delays, want)
			}
		})
	}
}

func TestOversizedBodyIsAnErrorAndNotStored(t *testing.T) {
	db := reconciliationDB(t)
	stubOctopusSleep(t)
	oversized := `{"results":[],"padding":"` + strings.Repeat("x", octopusMaxBodyBytes) + `"}`
	requests, closed := scriptOctopus(t, scriptedReply{status: 200, body: oversized})

	err := downloadAndStoreUsage(db, testConsumptionURL, "electricity")
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("got %v, want an over-limit error", err)
	}
	if *requests != 1 || *closed != 1 {
		t.Fatalf("made %d requests and closed %d bodies, want 1 of each", *requests, *closed)
	}
	var audit OctopusAPIResponse
	if err := db.First(&audit).Error; err != nil {
		t.Fatal(err)
	}
	if audit.StatusCode != 200 || len(audit.Body) != octopusMaxBodyBytes {
		t.Fatalf("audited status %d with %d body bytes, want the body cut at the limit", audit.StatusCode, len(audit.Body))
	}
}

func TestBodyAtTheLimitIsAccepted(t *testing.T) {
	db := reconciliationDB(t)
	prefix, suffix := `{"results":[],"padding":"`, `"}`
	body := prefix + strings.Repeat("x", octopusMaxBodyBytes-len(prefix)-len(suffix)) + suffix
	scriptOctopus(t, scriptedReply{status: 200, body: body})

	if err := downloadAndStoreUsage(db, testConsumptionURL, "electricity"); err != nil {
		t.Fatalf("body of exactly the limit was rejected: %v", err)
	}
}

func TestPaginatedResponseIsNotStoredAsSuccess(t *testing.T) {
	db := reconciliationDB(t)
	paginated := strings.Replace(onePageBody, `"next":null`, `"next":"https://example.test/consumption/?page=2"`, 1)
	requests, _ := scriptOctopus(t, scriptedReply{status: 200, body: paginated})

	err := downloadAndStoreUsage(db, testConsumptionURL, "electricity")
	if err == nil || !strings.Contains(err.Error(), "paginated") {
		t.Fatalf("got %v, want a pagination error", err)
	}
	if *requests != 1 {
		t.Fatalf("made %d requests, want 1", *requests)
	}
	var stored, audits int64
	db.Model(&Usage{}).Count(&stored)
	db.Model(&OctopusAPIResponse{}).Count(&audits)
	if stored != 0 || audits != 1 {
		t.Fatalf("stored %d readings and %d audit rows, want the page audited but not stored", stored, audits)
	}
}

func TestBodyWithoutResultsIsAnError(t *testing.T) {
	db := reconciliationDB(t)
	scriptOctopus(t, scriptedReply{status: 200, body: `{"detail":"unexpected"}`})

	if err := downloadAndStoreUsage(db, testConsumptionURL, "electricity"); err == nil {
		t.Fatal("a 200 without results was reported as success")
	}
}

func TestRequestsAskForAnExplicitPageSize(t *testing.T) {
	db := reconciliationDB(t)
	t.Setenv("OCTOPUS_API_KEY", "test-key")
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = testRoundTripper(func(request *http.Request) (*http.Response, error) {
		if got := request.URL.Query().Get("page_size"); got != "500" {
			t.Errorf("page_size=%q in %s, want 500", got, request.URL)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"count":0,"next":null,"previous":null,"results":[]}`))}, nil
	})
	from := time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC)

	if err := OctopusBackfillTask(db, from, from.Add(48*time.Hour), "both"); err != nil {
		t.Fatal(err)
	}
}
