/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package backupstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// UploadURLEnv configures an optional generic HTTPS PUT destination.
	UploadURLEnv         = "KRKN_BACKUP_UPLOAD_URL"
	DefaultUploadTimeout = 5 * time.Minute
)

// HTTPStore uploads an archive to one explicitly configured HTTPS resource.
// The endpoint must accept PUT requests and, when it is to be used for remote
// restore, GET requests for the same resource.
type HTTPStore struct {
	endpoint *url.URL
	client   *http.Client
}

// NewHTTPStore creates a generic HTTPS upload store. Credentials in URL user
// info and URL fragments are rejected; query parameters are allowed for
// caller-provided signed URLs.
func NewHTTPStore(rawURL string) (*HTTPStore, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return nil, fmt.Errorf("backup upload URL must be an HTTPS URL")
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("backup upload URLs must not contain embedded credentials")
	}
	if parsed.Fragment != "" {
		return nil, fmt.Errorf("backup upload URL must not contain a fragment")
	}

	return &HTTPStore{
		endpoint: parsed,
		client: &http.Client{
			Timeout: DefaultUploadTimeout,
			// A redirect could send the archive to an unintended destination.
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// Put uploads the archive with a streaming HTTPS PUT. The caller supplies the
// exact object name only for the Store interface; the configured URL is the
// destination and is not modified.
func (s *HTTPStore) Put(ctx context.Context, key string, source io.Reader, size int64) (Location, error) {
	if s == nil || s.endpoint == nil || s.client == nil {
		return Location{}, fmt.Errorf("HTTP backup store is not initialized")
	}
	if source == nil {
		return Location{}, fmt.Errorf("backup archive source must not be nil")
	}
	if size < 0 {
		return Location{}, fmt.Errorf("archive size must not be negative")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, s.endpoint.String(), source)
	if err != nil {
		return Location{}, fmt.Errorf("failed to construct backup upload request: %w", err)
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", contentTypeForKey(key))

	resp, err := s.client.Do(req)
	if err != nil {
		return Location{}, fmt.Errorf("backup upload failed: %w", sanitizeHTTPError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return Location{}, fmt.Errorf("backup upload server returned HTTP %d", resp.StatusCode)
	}

	return Location{Key: key, Reference: s.endpoint.String()}, nil
}

func sanitizeHTTPError(err error) error {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return err
	}
	parsed, parseErr := url.Parse(urlErr.URL)
	if parseErr == nil {
		parsed.RawQuery = ""
		parsed.Fragment = ""
		return fmt.Errorf("%s %s: %w", urlErr.Op, parsed.String(), sanitizeHTTPError(urlErr.Err))
	}
	return fmt.Errorf("%s request failed: %w", urlErr.Op, sanitizeHTTPError(urlErr.Err))
}

func contentTypeForKey(key string) string {
	if strings.HasSuffix(strings.ToLower(key), ".enc") {
		return "application/octet-stream"
	}
	return "application/gzip"
}
