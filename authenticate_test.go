/*
 Copyright © 2020-2026 Dell Inc. or its subsidiaries. All Rights Reserved.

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

package pmax

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dell/gopowermax/v2/api"
	v100 "github.com/dell/gopowermax/v2/types/v100"
	"github.com/stretchr/testify/assert"
)

// testPassword is a random credential generated per test run, so no password
// literal lives in the source.
var testPassword = func() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}()

func TestWithSymmetrixID(t *testing.T) {
	originalClient := &Client{}

	symID := "000123456789"
	newClient := originalClient.WithSymmetrixID(symID)

	// Type assertion to get the underlying *Client
	updatedClient, ok := newClient.(*Client)
	if !ok {
		t.Fatalf("Expected *Client, got %T", newClient)
	}

	if updatedClient.symmetrixID != symID {
		t.Errorf("Expected symmetrixID to be %s, got %s", symID, updatedClient.symmetrixID)
	}

	// Ensure original client is not modified
	if originalClient.symmetrixID != "" {
		t.Errorf("Expected original client symmetrixID to remain empty, got %s", originalClient.symmetrixID)
	}
}

// TestWithSymmetrixIDConcurrentIsolation reproduces how a driver uses the client:
// one Client is shared across every managed array and WithSymmetrixID is called
// per request. Each derived client must keep its own symmetrix ID, and the shared
// client must never be mutated.
func TestWithSymmetrixIDConcurrentIsolation(t *testing.T) {
	shared := &Client{
		configConnect: &ConfigConnect{Version: DefaultAPIVersion},
		versionState:  &versionState{},
	}

	symIDs := []string{"000000000001", "000000000002", "000000000003", "000000000004"}

	var wg sync.WaitGroup
	for _, symID := range symIDs {
		for i := 0; i < 50; i++ {
			wg.Add(1)
			go func(symID string) {
				defer wg.Done()
				derived := shared.WithSymmetrixID(symID).(*Client)
				assert.Equal(t, symID, derived.symmetrixID)
				assert.Equal(t, symID, derived.getDefaultHeaders()["symid"])
			}(symID)
		}
	}
	wg.Wait()

	assert.Empty(t, shared.symmetrixID, "shared client must not be mutated by WithSymmetrixID")
}

// TestWithSymmetrixIDSharesVersionState asserts the shallow copy observes version
// details detected by an Authenticate() on the client it was derived from. Drivers
// authenticate the shared client but issue requests through derived copies.
func TestWithSymmetrixIDSharesVersionState(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"version":"V10.3.0.0","api_version":"103"}`))
	}))
	defer srv.Close()

	c, err := NewClientWithArgs(srv.URL, "", true, false, "")
	assert.NoError(t, err)
	client := c.(*Client)

	derived := client.WithSymmetrixID("000000000001")

	// Derived before Authenticate: nothing detected yet.
	_, ok := derived.(VersionInfoProvider).DetectedVersionDetails()
	assert.False(t, ok)

	err = client.Authenticate(context.Background(), &ConfigConnect{
		Endpoint: srv.URL,
		Username: "testuser",
		Password: testPassword,
	})
	assert.NoError(t, err)

	// The copy taken before Authenticate still sees the detected details.
	vd, ok := derived.(VersionInfoProvider).DetectedVersionDetails()
	assert.True(t, ok)
	assert.Equal(t, "103", vd.APIVersion)
	assert.Equal(t, "V10.3.0.0", vd.Version)
}

func TestNewClient(t *testing.T) {
	tests := []struct {
		name             string
		endpoint         string
		appName          string
		insecure         string
		useCerts         string
		expectedInsecure bool
		expectedUseCerts bool
		expectError      bool
	}{
		{
			name:             "Valid environment variables",
			endpoint:         "https://powermax.example.com",
			appName:          "CSIApp",
			insecure:         "true",
			useCerts:         "false",
			expectedInsecure: true,
			expectedUseCerts: false,
			expectError:      false,
		},
		{
			name:             "UseCerts enabled",
			endpoint:         "https://powermax.example.com",
			appName:          "CSIApp",
			insecure:         "false",
			useCerts:         "true",
			expectedInsecure: false,
			expectedUseCerts: true,
			expectError:      false,
		},
		{
			name:        "Missing endpoint",
			endpoint:    "",
			appName:     "CSIApp",
			insecure:    "true",
			useCerts:    "true",
			expectError: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Set environment variables
			os.Setenv("CSI_POWERMAX_ENDPOINT", tc.endpoint)
			os.Setenv("CSI_APPLICATION_NAME", tc.appName)
			os.Setenv("CSI_POWERMAX_INSECURE", tc.insecure)
			os.Setenv("CSI_POWERMAX_USECERTS", tc.useCerts)

			client, err := NewClient()

			if tc.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, client)
				// Optionally, assert internal fields if accessible
			}

			// Clean up environment variables
			os.Unsetenv("CSI_POWERMAX_ENDPOINT")
			os.Unsetenv("CSI_APPLICATION_NAME")
			os.Unsetenv("CSI_POWERMAX_INSECURE")
			os.Unsetenv("CSI_POWERMAX_USECERTS")
		})
	}
}

func TestAuthenticate(t *testing.T) {
	tests := []struct {
		name            string
		serverBody      string
		serverStatus    int
		explicitVersion string
		wantErr         bool
		// checkErrUnknown asserts the returned error wraps ErrUnknownAPIVersion
		// (permanent); when false the error must NOT wrap it (transient).
		checkErrUnknown bool
		expectedVersion string
		// wantDetectedAPIVersion is the api_version DetectedVersionDetails() must
		// report after the call; "" means it must report nothing detected.
		wantDetectedAPIVersion string
	}{
		{
			name:                   "No explicit version - detected version used",
			serverBody:             `{"version":"V10.4","api_version":"104"}`,
			serverStatus:           http.StatusOK,
			explicitVersion:        "",
			expectedVersion:        "104",
			wantDetectedAPIVersion: "104",
		},
		{
			name:                   "No explicit version - detected 103",
			serverBody:             `{"version":"V10.3","api_version":"103"}`,
			serverStatus:           http.StatusOK,
			explicitVersion:        "",
			expectedVersion:        "103",
			wantDetectedAPIVersion: "103",
		},
		{
			name:                   "No explicit version - detected 101",
			serverBody:             `{"version":"V10.1","api_version":"101"}`,
			serverStatus:           http.StatusOK,
			explicitVersion:        "",
			expectedVersion:        "101",
			wantDetectedAPIVersion: "101",
		},
		{
			name:                   "Explicit version preserved",
			serverBody:             `{"version":"V10.4","api_version":"104"}`,
			serverStatus:           http.StatusOK,
			explicitVersion:        "104",
			expectedVersion:        "104",
			wantDetectedAPIVersion: "104",
		},
		{
			name:                   "Explicit version 102 with detected 103",
			serverBody:             `{"version":"V10.3","api_version":"103"}`,
			serverStatus:           http.StatusOK,
			explicitVersion:        "102",
			expectedVersion:        "102",
			wantDetectedAPIVersion: "103",
		},
		{
			name:            "No APIVersion in response - error",
			serverBody:      `{"version":"V9.1"}`,
			serverStatus:    http.StatusOK,
			explicitVersion: "",
			wantErr:         true,
			checkErrUnknown: true,
		},
		{
			name:            "Empty api_version - error",
			serverBody:      `{"version":"V10.4","api_version":""}`,
			serverStatus:    http.StatusOK,
			explicitVersion: "",
			wantErr:         true,
			checkErrUnknown: true,
		},
		{
			name:            "Non-numeric api_version - error",
			serverBody:      `{"version":"V10.4","api_version":"abc"}`,
			serverStatus:    http.StatusOK,
			explicitVersion: "",
			wantErr:         true,
			checkErrUnknown: true,
		},
		{
			name:            "Zero api_version - error",
			serverBody:      `{"version":"V10.4","api_version":"0"}`,
			explicitVersion: "",
			serverStatus:    http.StatusOK,
			wantErr:         true,
			checkErrUnknown: true,
		},
		{
			name:            "Negative api_version - error",
			serverBody:      `{"version":"V10.4","api_version":"-104"}`,
			explicitVersion: "",
			serverStatus:    http.StatusOK,
			wantErr:         true,
			checkErrUnknown: true,
		},
		{
			name:            "Signed api_version - error",
			serverBody:      `{"version":"V10.4","api_version":"+104"}`,
			explicitVersion: "",
			serverStatus:    http.StatusOK,
			wantErr:         true,
			checkErrUnknown: true,
		},
		{
			name:            "Leading-zero api_version - error",
			serverBody:      `{"version":"V10.4","api_version":"0104"}`,
			explicitVersion: "",
			serverStatus:    http.StatusOK,
			wantErr:         true,
			checkErrUnknown: true,
		},
		{
			name:            "Whitespace api_version - error",
			serverBody:      `{"version":"V10.4","api_version":" 104"}`,
			explicitVersion: "",
			serverStatus:    http.StatusOK,
			wantErr:         true,
			checkErrUnknown: true,
		},
		{
			name:            "Explicit version with malformed api_version still succeeds",
			serverBody:      `{"version":"V10.4","api_version":"+104"}`,
			serverStatus:    http.StatusOK,
			explicitVersion: "103",
			expectedVersion: "103",
		},
		{
			// Backward compatibility: a caller that pins a version does not depend
			// on detection, so an undeterminable api_version must not fail it.
			name:            "Explicit version with missing api_version still succeeds",
			serverBody:      `{"version":"V9.1"}`,
			serverStatus:    http.StatusOK,
			explicitVersion: "104",
			expectedVersion: "104",
		},
		{
			name:            "Explicit version with non-numeric api_version still succeeds",
			serverBody:      `{"version":"V10.4","api_version":"abc"}`,
			serverStatus:    http.StatusOK,
			explicitVersion: "104",
			expectedVersion: "104",
		},
		{
			name:         "HTTP error from server",
			serverBody:   `{"message":"Internal Server Error"}`,
			serverStatus: http.StatusInternalServerError,
			wantErr:      true,
		},
		{
			name:         "Unauthorized from server",
			serverBody:   `{"message":"Unauthorized"}`,
			serverStatus: http.StatusUnauthorized,
			wantErr:      true,
		},
		{
			name:         "Invalid JSON response causes decode error",
			serverBody:   `not-json{{{`,
			serverStatus: http.StatusOK,
			wantErr:      true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotAuth string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth = r.Header.Get("Authorization")
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
				w.WriteHeader(tc.serverStatus)
				w.Write([]byte(tc.serverBody))
			}))
			defer srv.Close()

			c, err := NewClientWithArgs(srv.URL, "", true, false, "")
			assert.NoError(t, err)

			client := c.(*Client)
			client.SetToken("stale-token")
			versionBefore := client.version
			headersBefore := client.headers

			err = client.Authenticate(context.Background(), &ConfigConnect{
				Endpoint: srv.URL,
				Username: "testuser",
				Password: testPassword,
				Version:  tc.explicitVersion,
			})

			// The stale bearer token must not override Basic auth on the version request.
			assert.True(t, strings.HasPrefix(gotAuth, "Basic "), "version request must use Basic auth")

			if tc.wantErr {
				assert.Error(t, err)
				assert.Equal(t, "stale-token", client.api.GetToken(), "bearer token must be restored after a failed Authenticate")
				if tc.checkErrUnknown {
					assert.True(t, errors.Is(err, ErrUnknownAPIVersion), "error should wrap ErrUnknownAPIVersion")
					assert.True(t, strings.HasPrefix(err.Error(), "Unable to determine Unisphere version: "), "unexpected message: %s", err.Error())
				} else {
					assert.False(t, errors.Is(err, ErrUnknownAPIVersion), "error should not wrap ErrUnknownAPIVersion")
				}
				// SFR-4: a failed Authenticate() leaves client state untouched.
				assert.Equal(t, versionBefore, client.version, "client version must be unchanged")
				assert.Equal(t, versionBefore, client.configConnect.Version, "configConnect version must be unchanged")
				assert.Equal(t, headersBefore, client.headers, "headers must be unchanged")
				_, ok := client.DetectedVersionDetails()
				assert.False(t, ok, "no version details should be recorded after a failed Authenticate")
				return
			}

			assert.NoError(t, err)
			assert.Empty(t, client.api.GetToken(), "bearer token is cleared on a successful Authenticate")
			assert.Equal(t, tc.expectedVersion, client.version)
			assert.Equal(t, tc.expectedVersion, client.configConnect.Version)
			// SFR-2: Accept and Content-Type must carry the version actually used.
			wantHeader := "application/json;version=" + tc.expectedVersion
			assert.Equal(t, wantHeader, client.headers.accept, "Accept header must use the version in effect")
			assert.Equal(t, wantHeader, client.headers.contentType, "Content-Type header must use the version in effect")

			vd, ok := client.DetectedVersionDetails()
			if tc.wantDetectedAPIVersion == "" {
				assert.False(t, ok, "no version details should be recorded when api_version is unusable")
			} else {
				assert.True(t, ok)
				assert.Equal(t, tc.wantDetectedAPIVersion, vd.APIVersion)
			}
		})
	}
}

func TestClientGettersSetters(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"version":"V10.4","api_version":"104"}`))
	}))
	defer srv.Close()

	c, err := NewClientWithArgs(srv.URL, "testapp", true, false, "")
	assert.NoError(t, err)
	client := c.(*Client)

	t.Run("SetContextTimeout", func(t *testing.T) {
		result := client.SetContextTimeout(30 * time.Second)
		assert.Equal(t, client, result)
		assert.Equal(t, 30*time.Second, client.contextTimeout)
	})

	t.Run("GetHTTPClient", func(t *testing.T) {
		httpClient := client.GetHTTPClient()
		assert.NotNil(t, httpClient)
	})

	t.Run("SetToken", func(_ *testing.T) {
		client.SetToken("test-token")
	})

	t.Run("SetCustomHTTPHeaders", func(_ *testing.T) {
		headers := http.Header{"X-Custom": []string{"value"}}
		client.SetCustomHTTPHeaders(headers)
	})

	t.Run("GetCustomHTTPHeaders", func(t *testing.T) {
		headers := http.Header{"X-Custom": []string{"value"}}
		client.SetCustomHTTPHeaders(headers)
		got := client.GetCustomHTTPHeaders()
		assert.Equal(t, headers, got)
	})

	t.Run("SetRequestObserver", func(t *testing.T) {
		// Create a mock observer
		mockObserver := &mockRequestObserver{}
		client.SetRequestObserver(mockObserver)

		// Verify the observer was set by making a request and checking if it was called
		_, err := client.GetVersionDetails(context.Background())
		// Don't assert error - just verify observer was called regardless of success/failure

		// The observer should have been called if it was properly set
		assert.True(t, mockObserver.called, "Observer should have been called")
		assert.Equal(t, "GET", mockObserver.lastObservation.Method)
		_ = err // Use err to avoid unused variable warning
	})
}

// mockRequestObserver is a mock implementation of RequestObserver for testing
type mockRequestObserver struct {
	called          bool
	lastObservation api.RequestObservation
}

func (m *mockRequestObserver) ObservePowerMaxRequest(obs api.RequestObservation) {
	m.called = true
	m.lastObservation = obs
}

func TestNewClientWithArgs_RequestObserver(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"version":"V10.4","api_version":"104"}`))
	}))
	defer srv.Close()

	observer := &mockRequestObserver{}
	c, err := NewClientWithArgs(srv.URL, "testapp", true, false, "")
	assert.NoError(t, err)
	client := c.(*Client)

	client.SetRequestObserver(observer)

	// Make a request to trigger the observer
	_, err = client.GetVersionDetails(context.Background())
	// Don't assert error - just verify observer was called regardless of success/failure

	// Verify observer was called
	assert.True(t, observer.called, "Observer should have been called")
	assert.Equal(t, "GET", observer.lastObservation.Method)
	_ = err // Use err to avoid unused variable warning
}

func TestAuthenticateVersionPath(t *testing.T) {
	var mu sync.Mutex
	var versionRequests, otherRequests int
	var lastPath string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if r.URL.Path == "/univmax/restapi/version" {
			versionRequests++
		} else {
			otherRequests++
			lastPath = r.URL.Path
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		if r.URL.Path == "/univmax/restapi/version" {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"version":"V10.3","api_version":"103"}`))
		} else if r.URL.Path == "/univmax/restapi/103/system/symmetrix/000123" {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"symmetrixId":"000123"}`))
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := NewClientWithArgs(srv.URL, "", true, false, "")
	assert.NoError(t, err)

	client := c.(*Client)
	err = client.Authenticate(context.Background(), &ConfigConnect{
		Endpoint: srv.URL,
		Username: "testuser",
		Password: testPassword,
		Version:  "",
	})
	assert.NoError(t, err)
	assert.Equal(t, "103", client.version)

	// Make a follow-up request to verify it uses the detected version
	_, err = client.GetSymmetrixByID(context.Background(), "000123")
	assert.NoError(t, err)

	// Verify the follow-up request used the detected version path
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, "/univmax/restapi/103/system/symmetrix/000123", lastPath)
	// Verify exactly one version request was made
	assert.Equal(t, 1, versionRequests, "Authenticate() must make exactly one version request")
	assert.Equal(t, 1, otherRequests, "only the follow-up GetSymmetrixByID request is expected")
}

func TestDetectedVersionDetails(t *testing.T) {
	tests := []struct {
		name            string
		serverBody      string
		explicitVersion string
		wantVersion     string
		wantAPIVersion  string
		wantOK          bool
	}{
		{
			name:            "Success - detected version stored",
			serverBody:      `{"version":"V10.3.0.0","api_version":"103"}`,
			explicitVersion: "",
			wantVersion:     "V10.3.0.0",
			wantAPIVersion:  "103",
			wantOK:          true,
		},
		{
			name:            "Success - explicit version still stores detected",
			serverBody:      `{"version":"V10.4.0.0","api_version":"104"}`,
			explicitVersion: "102",
			wantVersion:     "V10.4.0.0",
			wantAPIVersion:  "104",
			wantOK:          true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
				w.WriteHeader(http.StatusOK)
				w.Write([]byte(tc.serverBody))
			}))
			defer srv.Close()

			c, err := NewClientWithArgs(srv.URL, "", true, false, "")
			assert.NoError(t, err)

			client := c.(*Client)

			// Before Authenticate, should return false
			vd, ok := client.DetectedVersionDetails()
			assert.False(t, ok)
			assert.Equal(t, v100.VersionDetails{}, vd)

			err = client.Authenticate(context.Background(), &ConfigConnect{
				Endpoint: srv.URL,
				Username: "testuser",
				Password: testPassword,
				Version:  tc.explicitVersion,
			})
			assert.NoError(t, err)

			// After successful Authenticate, should return detected version
			vd, ok = client.DetectedVersionDetails()
			assert.True(t, ok)
			assert.Equal(t, tc.wantVersion, vd.Version)
			assert.Equal(t, tc.wantAPIVersion, vd.APIVersion)
		})
	}
}

func TestDetectedVersionDetailsFailedAuthenticate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"message":"Internal Server Error"}`))
	}))
	defer srv.Close()

	c, err := NewClientWithArgs(srv.URL, "", true, false, "")
	assert.NoError(t, err)

	client := c.(*Client)

	// Before Authenticate, should return false
	vd, ok := client.DetectedVersionDetails()
	assert.False(t, ok)
	assert.Equal(t, v100.VersionDetails{}, vd)

	err = client.Authenticate(context.Background(), &ConfigConnect{
		Endpoint: srv.URL,
		Username: "testuser",
		Password: testPassword,
		Version:  "",
	})
	assert.Error(t, err)

	// After failed Authenticate, should still return false
	vd, ok = client.DetectedVersionDetails()
	assert.False(t, ok)
	assert.Equal(t, v100.VersionDetails{}, vd)
}

// TestFailedAuthenticateKeepsPreviousState asserts SFR-4/SFR-7: once an Authenticate()
// has succeeded, a later failing one (here: unusable api_version, then HTTP 500)
// must leave the detected details, version and headers exactly as they were.
func TestFailedAuthenticateKeepsPreviousState(t *testing.T) {
	var mu sync.Mutex
	status, body := http.StatusOK, `{"version":"V10.3.0.0","api_version":"103"}`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		s, b := status, body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		w.WriteHeader(s)
		_, _ = w.Write([]byte(b))
	}))
	defer srv.Close()

	c, err := NewClientWithArgs(srv.URL, "", true, false, "")
	assert.NoError(t, err)
	client := c.(*Client)

	cfg := func() *ConfigConnect {
		return &ConfigConnect{Endpoint: srv.URL, Username: "testuser", Password: testPassword}
	}
	assert.NoError(t, client.Authenticate(context.Background(), cfg()))

	vdBefore, ok := client.DetectedVersionDetails()
	assert.True(t, ok)
	assert.Equal(t, "103", vdBefore.APIVersion)
	versionBefore := client.version
	headersBefore := client.headers

	for name, resp := range map[string]struct {
		status int
		body   string
	}{
		"unusable api_version": {http.StatusOK, `{"version":"V10.4.0.0","api_version":"abc"}`},
		"server error":         {http.StatusInternalServerError, `{"message":"Internal Server Error"}`},
	} {
		mu.Lock()
		status, body = resp.status, resp.body
		mu.Unlock()

		assert.Error(t, client.Authenticate(context.Background(), cfg()), name)

		vd, ok := client.DetectedVersionDetails()
		assert.True(t, ok, name)
		assert.Equal(t, vdBefore, vd, "%s: detected details must be unchanged", name)
		assert.Equal(t, versionBefore, client.version, "%s: version must be unchanged", name)
		assert.Equal(t, versionBefore, client.configConnect.Version, "%s: configConnect version must be unchanged", name)
		assert.Equal(t, headersBefore, client.headers, "%s: headers must be unchanged", name)
	}
}

func TestDetectedVersionDetailsConcurrent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"version":"V10.3.0.0","api_version":"103"}`))
	}))
	defer srv.Close()

	c, err := NewClientWithArgs(srv.URL, "", true, false, "")
	assert.NoError(t, err)

	client := c.(*Client)

	// Repeated Authenticate() writes overlapping with continuous reads, all
	// released at once so the race detector has a real window to observe. Run
	// with -race for this test to be meaningful.
	const readers = 8
	const iterations = 50

	var wg sync.WaitGroup
	start := make(chan struct{})

	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < iterations; i++ {
			err := client.Authenticate(context.Background(), &ConfigConnect{
				Endpoint: srv.URL,
				Username: "testuser",
				Password: testPassword,
			})
			assert.NoError(t, err)
		}
	}()

	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < iterations; j++ {
				// A read must never observe a half-written value: either nothing
				// is detected yet, or the whole record is present.
				if vd, ok := client.DetectedVersionDetails(); ok {
					assert.Equal(t, "V10.3.0.0", vd.Version)
					assert.Equal(t, "103", vd.APIVersion)
				}
			}
		}()
	}

	close(start)
	wg.Wait()

	// Final check
	vd, ok := client.DetectedVersionDetails()
	assert.True(t, ok)
	assert.Equal(t, "V10.3.0.0", vd.Version)
	assert.Equal(t, "103", vd.APIVersion)
}

// TestAuthenticateConcurrentWithRequests overlaps repeated Authenticate() calls
// (which flip the detected version between 103 and 104) with requests issued
// through the base client and through WithSymmetrixID copies. Run with -race. A
// request issued through a WithSymmetrixID copy must use one version for both its
// URL path and its Accept header.
func TestAuthenticateConcurrentWithRequests(t *testing.T) {
	var versionCalls, mismatches atomic.Int64
	const prefix = "/univmax/restapi/"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		if r.URL.Path == prefix+"version" {
			apiVersion := "103"
			if versionCalls.Add(1)%2 == 0 {
				apiVersion = "104"
			}
			_, _ = w.Write([]byte(`{"version":"V10.x","api_version":"` + apiVersion + `"}`))
			return
		}
		pathVersion, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, prefix), "/")
		if r.Header.Get("Accept") != "application/json;version="+pathVersion && r.Header.Get("symid") != "" {
			mismatches.Add(1)
		}
		_, _ = w.Write([]byte(`{"symmetrixId":[]}`))
	}))
	defer srv.Close()

	c, err := NewClientWithArgs(srv.URL, "", true, false, "")
	assert.NoError(t, err)
	client := c.(*Client)
	cfg := func() *ConfigConnect {
		return &ConfigConnect{Endpoint: srv.URL, Username: "testuser", Password: testPassword}
	}
	assert.NoError(t, client.Authenticate(context.Background(), cfg()))

	const workers = 8
	const iterations = 40
	var wg sync.WaitGroup
	start := make(chan struct{})

	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < iterations; j++ {
				assert.NoError(t, client.Authenticate(context.Background(), cfg()))
			}
		}()
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			for j := 0; j < iterations; j++ {
				derived := client.WithSymmetrixID("000123456789")
				_, err := derived.GetSymmetrixIDList(context.Background())
				assert.NoError(t, err)
				if i%2 == 0 {
					_, err = client.GetSymmetrixIDList(context.Background())
					assert.NoError(t, err)
				}
				_, _ = client.DetectedVersionDetails()
			}
		}(i)
	}

	close(start)
	wg.Wait()

	assert.Zero(t, mismatches.Load(), "requests through a WithSymmetrixID copy must not mix versions")
	assert.Contains(t, []string{"103", "104"}, client.version)
	assert.Equal(t, "application/json;version="+client.version, client.headers.accept)
}

func TestValidateAPIVersion(t *testing.T) {
	for _, v := range []string{"100", "104", "9", "1000"} {
		assert.NoError(t, validateAPIVersion(v), v)
	}
	for _, v := range []string{"", "0", "-1", "+104", "0104", " 104", "104 ", "1.04", "abc", "99999999999999999999"} {
		err := validateAPIVersion(v)
		assert.Error(t, err, "%q", v)
		assert.True(t, errors.Is(err, ErrUnknownAPIVersion), "%q", v)
	}
}

func TestVersionInfoProviderInterface(_ *testing.T) {
	// Compile-time assertion that *Client implements VersionInfoProvider
	var _ VersionInfoProvider = (*Client)(nil)
}

func TestNoVersionRetry(t *testing.T) {
	var mu sync.Mutex
	var versionRequestCount int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/univmax/restapi/version" {
			mu.Lock()
			versionRequestCount++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"version":"V10.3","api_version":"103"}`))
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := NewClientWithArgs(srv.URL, "", true, false, "")
	assert.NoError(t, err)

	client := c.(*Client)
	err = client.Authenticate(context.Background(), &ConfigConnect{
		Endpoint: srv.URL,
		Username: "testuser",
		Password: testPassword,
		Version:  "",
	})
	assert.NoError(t, err)

	// Verify exactly one version request was made (no retry)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 1, versionRequestCount)
}

func TestAPIVersionConstants(t *testing.T) {
	// Verify MinSupportedAPIVersion is defined as 101
	assert.Equal(t, 101, MinSupportedAPIVersion)

	// Verify DefaultAPIVersion remains "100"
	assert.Equal(t, "100", DefaultAPIVersion)

	// Verify fresh client starts with DefaultAPIVersion before Authenticate
	c, err := NewClientWithArgs("https://test.example.com", "", true, false, "")
	assert.NoError(t, err)
	client := c.(*Client)
	assert.Equal(t, "100", client.version)
	assert.Equal(t, "100", client.configConnect.Version)
}
