package backupstore

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestNewHTTPStoreRejectsUnsafeURLs(t *testing.T) {
	for _, rawURL := range []string{
		"http://storage.example.test/backup.tar.gz",
		"https://user:password@storage.example.test/backup.tar.gz",
		"https://storage.example.test/backup.tar.gz#fragment",
		"storage.example.test/backup.tar.gz",
	} {
		if _, err := NewHTTPStore(rawURL); err == nil {
			t.Errorf("NewHTTPStore(%q) accepted an unsafe URL", rawURL)
		}
	}
}

func TestHTTPStorePut(t *testing.T) {
	const archive = "encrypted-archive"
	var requestMethod, requestContentType string
	var requestLength int64
	var requestBody []byte

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestMethod = r.Method
		requestContentType = r.Header.Get("Content-Type")
		requestLength = r.ContentLength
		requestBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	store, err := NewHTTPStore(server.URL + "?signature=test")
	if err != nil {
		t.Fatalf("NewHTTPStore() error = %v", err)
	}
	store.client = server.Client()

	location, err := store.Put(context.Background(), "backup.tar.gz.enc", strings.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if requestMethod != http.MethodPut {
		t.Errorf("method = %q, want PUT", requestMethod)
	}
	if requestContentType != "application/octet-stream" {
		t.Errorf("content type = %q, want application/octet-stream", requestContentType)
	}
	if requestLength != int64(len(archive)) {
		t.Errorf("content length = %d, want %d", requestLength, len(archive))
	}
	if string(requestBody) != archive {
		t.Errorf("body = %q, want %q", requestBody, archive)
	}
	if location.Reference != server.URL+"?signature=test" {
		t.Errorf("reference = %q, want upload URL", location.Reference)
	}
}

func TestHTTPStorePutRejectsFailure(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "rejected", http.StatusForbidden)
	}))
	defer server.Close()

	store, err := NewHTTPStore(server.URL)
	if err != nil {
		t.Fatalf("NewHTTPStore() error = %v", err)
	}
	store.client = server.Client()

	_, err = store.Put(context.Background(), "backup.tar.gz", strings.NewReader("archive"), int64(len("archive")))
	if err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("Put() error = %v, want HTTP 403", err)
	}
}

func TestHTTPStorePutRedactsSignedURLFromErrors(t *testing.T) {
	store, err := NewHTTPStore("https://storage.example.test/backup.tar.gz?signature=secret")
	if err != nil {
		t.Fatalf("NewHTTPStore() error = %v", err)
	}
	store.client = &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, &url.Error{Op: http.MethodPut, URL: store.endpoint.String(), Err: errors.New("connection failed")}
		}),
	}

	_, err = store.Put(context.Background(), "backup.tar.gz", strings.NewReader("archive"), int64(len("archive")))
	if err == nil {
		t.Fatal("Put() unexpectedly succeeded")
	}
	if strings.Contains(err.Error(), "signature=secret") {
		t.Fatalf("Put() error leaked the signed URL: %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}
