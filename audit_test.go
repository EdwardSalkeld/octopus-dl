package main

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestMissingAPIKeyIsNotAuditedOrRequested(t *testing.T) {
	db := reconciliationDB(t)
	t.Setenv("OCTOPUS_API_KEY", "")
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = testRoundTripper(func(request *http.Request) (*http.Response, error) {
		t.Errorf("request made without an API key: %s", request.URL)
		return nil, errors.New("no request expected")
	})

	err := downloadAndStoreUsage(db, "https://example.test/consumption/", "electricity")
	if !errors.Is(err, errOctopusAPIKeyMissing) {
		t.Fatalf("got %v, want the missing API key error", err)
	}
	if err.Error() != "OCTOPUS_API_KEY is not set" {
		t.Fatalf("unexpected message %q", err)
	}
	var audits int64
	db.Model(&OctopusAPIResponse{}).Count(&audits)
	if audits != 0 {
		t.Fatalf("missing API key wrote %d audit rows, want none", audits)
	}
}

func TestAuditFailureDoesNotHideTheRequestError(t *testing.T) {
	db := reconciliationDB(t)
	t.Setenv("OCTOPUS_API_KEY", "test-key")
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = testRoundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 404, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("not found"))}, nil
	})
	if err := db.Migrator().DropTable(&OctopusAPIResponse{}); err != nil {
		t.Fatal(err)
	}

	err := downloadAndStoreUsage(db, "https://example.test/consumption/", "electricity")
	if err == nil {
		t.Fatal("failed request and failed audit were reported as success")
	}
	if !strings.Contains(err.Error(), "status code 404") {
		t.Errorf("request error was replaced by the audit error: %v", err)
	}
	if !strings.Contains(err.Error(), "recording Octopus API response") {
		t.Errorf("audit error missing: %v", err)
	}
}
