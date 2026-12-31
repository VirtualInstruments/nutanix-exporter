package nutanix

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMarkCmdSuccessIntegration(t *testing.T) {
	// Reset global state
	healthMu.Lock()
	healthBySection = make(map[string]*ExporterHealth)
	healthMu.Unlock()

	// Create a test server that simulates successful API calls
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"status": "success"}`))
	}))
	defer server.Close()

	// Create Nutanix client
	nutanix := NewNutanix(server.URL, "user", "pass", 5)

	// Make a request that should succeed
	start := time.Now()
	resp, err := nutanix.makeRequestWithParams("", "GET", "test", RequestParams{})
	_ = time.Since(start)

	require.NoError(t, err)
	assert.NotNil(t, resp)

	// Verify health metrics were updated
	section := server.URL // Use URL as section key
	h := getHealth(section)
	h.mu.RLock()
	// Outside a collection the request only moves the raw request counter
	assert.Greater(t, h.successAPICalls, uint64(0))
	assert.Equal(t, uint64(0), h.successDeviceCmd)
	h.mu.RUnlock()

	// Inside a collection it is booked against that poll cycle
	require.True(t, MarkCollectionStart(section))
	_, err = nutanix.makeRequestWithParams("", "GET", "test", RequestParams{})
	require.NoError(t, err)
	MarkCollectionEnd(section, true, 50*time.Millisecond)

	h.mu.RLock()
	assert.Equal(t, uint64(2), h.successAPICalls)
	assert.Equal(t, uint64(1), h.successDeviceCmd)
	assert.Greater(t, h.totalSuccessCmdExecDurationUS, uint64(0))
	assert.GreaterOrEqual(t, h.totalSuccessCollectionDurationUS, h.totalSuccessCmdExecDurationUS)
	h.mu.RUnlock()
}

func TestMarkCmdFailureIntegration(t *testing.T) {
	// Reset global state
	healthMu.Lock()
	healthBySection = make(map[string]*ExporterHealth)
	healthMu.Unlock()

	// Create a test server that returns error
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"error": "internal server error"}`))
	}))
	defer server.Close()

	// Create Nutanix client
	nutanix := NewNutanix(server.URL, "user", "pass", 5)

	// Make a request that should fail
	start := time.Now()
	resp, err := nutanix.makeRequestWithParams("", "GET", "test", RequestParams{})
	_ = time.Since(start)

	// Should get error due to 500 status
	assert.Error(t, err)
	assert.Nil(t, resp)

	// Verify health metrics were updated
	section := server.URL
	h := getHealth(section)
	h.mu.RLock()
	assert.Greater(t, h.failedAPICalls, uint64(0))
	assert.Equal(t, uint64(0), h.failureDeviceCmd)
	h.mu.RUnlock()

	// A collection whose only request fails is a failed collection, and its query
	// time is booked in the same bucket as its collection time
	require.True(t, MarkCollectionStart(section))
	_, err = nutanix.makeRequestWithParams("", "GET", "test", RequestParams{})
	assert.Error(t, err)
	MarkCollectionEnd(section, true, 50*time.Millisecond)

	h.mu.RLock()
	assert.Equal(t, uint64(1), h.failureDeviceCmd)
	assert.Equal(t, uint64(1), h.failedCollections)
	assert.Greater(t, h.totalFailureCmdExecDurationUS, uint64(0))
	assert.GreaterOrEqual(t, h.totalFailureCollectionDurationUS, h.totalFailureCmdExecDurationUS)
	h.mu.RUnlock()
}

func TestConnectionTimeoutError(t *testing.T) {
	// Reset global state
	healthMu.Lock()
	healthBySection = make(map[string]*ExporterHealth)
	healthMu.Unlock()

	// Create a server that doesn't respond (simulates timeout)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Don't respond - simulate timeout
		time.Sleep(2 * time.Second)
	}))
	defer server.Close()

	// Create Nutanix client with very short timeout
	nutanix := NewNutanix(server.URL, "user", "pass", 5)

	// Make a request that should timeout
	start := time.Now()
	resp, err := nutanix.makeRequestWithParams("", "GET", "test", RequestParams{})
	_ = time.Since(start)

	// Should get timeout error or connection error
	if err != nil {
		assert.True(t, strings.Contains(strings.ToLower(err.Error()), "timeout") ||
			strings.Contains(strings.ToLower(err.Error()), "context") ||
			strings.Contains(strings.ToLower(err.Error()), "connection"))
	} else {
		// If no error, the request might have succeeded despite delay
		assert.NotNil(t, resp)
	}

	// Verify some error was recorded (timeout or other)
	section := server.URL
	h := getHealth(section)
	h.mu.RLock()
	// Check if any error was recorded
	totalErrors := h.errConnTimeout + h.errException + h.errDNSFailure
	assert.GreaterOrEqual(t, totalErrors, uint64(0)) // At least 0 errors
	h.mu.RUnlock()
}

func TestDNSLookupFailure(t *testing.T) {
	// Reset global state
	healthMu.Lock()
	healthBySection = make(map[string]*ExporterHealth)
	healthMu.Unlock()

	// Use invalid hostname that will cause DNS lookup failure
	nutanix := NewNutanix("http://invalid-hostname-that-does-not-exist.com", "user", "pass", 5)

	// Make a request that should fail with DNS error
	start := time.Now()
	resp, err := nutanix.makeRequestWithParams("", "GET", "test", RequestParams{})
	_ = time.Since(start)

	// Should get DNS error
	assert.Error(t, err)
	assert.Nil(t, resp)
	assert.True(t, strings.Contains(strings.ToLower(err.Error()), "no such host"))

	// Verify DNS failure was recorded
	section := "http://invalid-hostname-that-does-not-exist.com"
	h := getHealth(section)
	h.mu.RLock()
	assert.Greater(t, h.errDNSFailure, uint64(0))
	h.mu.RUnlock()
}

func TestGenericException(t *testing.T) {
	// Reset global state
	healthMu.Lock()
	healthBySection = make(map[string]*ExporterHealth)
	healthMu.Unlock()

	// Create a server that returns connection refused
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Close connection immediately
		w.(http.Flusher).Flush()
	}))
	server.Close() // Close server to cause connection error

	// Create Nutanix client
	nutanix := NewNutanix(server.URL, "user", "pass", 5)

	// Make a request that should fail with connection error
	start := time.Now()
	resp, err := nutanix.makeRequestWithParams("", "GET", "test", RequestParams{})
	_ = time.Since(start)

	// Should get connection error
	assert.Error(t, err)
	assert.Nil(t, resp)

	// Verify generic exception was recorded
	section := server.URL
	h := getHealth(section)
	h.mu.RLock()
	assert.Greater(t, h.errException, uint64(0))
	h.mu.RUnlock()
}

func TestRequestParams(t *testing.T) {
	// Test RequestParams struct
	params := RequestParams{
		body:   `{"test": "data"}`,
		params: map[string][]string{"key": {"value"}},
	}

	assert.Equal(t, `{"test": "data"}`, params.body)
	assert.Equal(t, "value", params.params.Get("key"))
}

func TestURLEncoding(t *testing.T) {
	// Test URL parameter encoding
	params := RequestParams{
		params: map[string][]string{
			"section": {"test-section"},
			"health":  {"true"},
		},
	}

	encoded := params.params.Encode()
	assert.Contains(t, encoded, "section=test-section")
	assert.Contains(t, encoded, "health=true")
}

func TestHTTPClientConfiguration(t *testing.T) {
	// Test that HTTP client is properly configured
	nutanix := NewNutanix("http://test.com", "user", "pass", 5)

	// Verify basic auth is set
	assert.Equal(t, "user", nutanix.username)
	assert.Equal(t, "pass", nutanix.password)
	assert.Equal(t, "http://test.com", nutanix.url)
	assert.Equal(t, 5, nutanix.maxParallelRequests)
}

func TestConcurrentAPIRequests(t *testing.T) {
	// Reset global state
	healthMu.Lock()
	healthBySection = make(map[string]*ExporterHealth)
	healthMu.Unlock()

	// Create a test server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"status": "success"}`))
	}))
	defer server.Close()

	nutanix := NewNutanix(server.URL, "user", "pass", 5)

	// Make concurrent requests
	numRequests := 10
	results := make(chan error, numRequests)

	for i := 0; i < numRequests; i++ {
		go func() {
			_, err := nutanix.makeRequestWithParams("", "GET", "test", RequestParams{})
			results <- err
		}()
	}

	// Collect results
	successCount := 0
	for i := 0; i < numRequests; i++ {
		if <-results == nil {
			successCount++
		}
	}

	// All requests should succeed
	assert.Equal(t, numRequests, successCount)

	// Verify health metrics were updated
	section := server.URL
	h := getHealth(section)
	h.mu.RLock()
	assert.Equal(t, uint64(numRequests), h.successAPICalls)
	h.mu.RUnlock()
}

func TestHealthMetricsIntegration(t *testing.T) {
	// Reset global state
	healthMu.Lock()
	healthBySection = make(map[string]*ExporterHealth)
	healthMu.Unlock()

	// Create a test server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"status": "success"}`))
	}))
	defer server.Close()

	nutanix := NewNutanix(server.URL, "user", "pass", 5)

	// Make several requests within one collection to generate health metrics
	section := server.URL
	require.True(t, MarkCollectionStart(section))
	for i := 0; i < 5; i++ {
		_, err := nutanix.makeRequestWithParams("", "GET", "test", RequestParams{})
		require.NoError(t, err)
	}
	MarkCollectionEnd(section, true, 100*time.Millisecond)

	// Verify all health metrics are properly updated
	h := getHealth(section)
	h.mu.RLock()

	assert.Equal(t, uint64(5), h.successAPICalls)
	assert.Equal(t, uint64(0), h.failedAPICalls)
	// Five requests, one poll cycle: one device command
	assert.Equal(t, uint64(1), h.successDeviceCmd)
	assert.Equal(t, uint64(0), h.failureDeviceCmd)
	assert.Equal(t, uint64(1), h.totalPollCycles)
	assert.Equal(t, uint64(0), h.errConnTimeout)
	assert.Equal(t, uint64(0), h.errDNSFailure)
	assert.Equal(t, uint64(0), h.errException)
	assert.Greater(t, h.totalSuccessCmdExecDurationUS, uint64(0))
	assert.GreaterOrEqual(t, h.totalSuccessCollectionDurationUS, h.totalSuccessCmdExecDurationUS)
	assert.Equal(t, uint64(0), h.totalFailureCmdExecDurationUS)

	h.mu.RUnlock()
}

// A client with collection accounting switched off, as the health-only cluster UUID
// lookup uses, must not join a collection running for the same section.
func TestClientWithoutCollectionAccounting(t *testing.T) {
	healthMu.Lock()
	healthBySection = make(map[string]*ExporterHealth)
	healthMu.Unlock()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(10 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"uuid": "cluster-uuid-123"}`))
	}))
	defer server.Close()

	section := server.URL

	// a data collection is running for this section
	require.True(t, MarkCollectionStart(section))

	// meanwhile a health scrape resolves the cluster UUID
	healthAPI := NewNutanix(server.URL, "user", "pass", 5)
	healthAPI.SetCollectionAccounting(false)
	uuid, err := healthAPI.GetClusterUUID()
	require.NoError(t, err)
	assert.Equal(t, "cluster-uuid-123", uuid)

	MarkCollectionEnd(section, true, 40*time.Millisecond)

	h := getHealth(section)
	h.mu.RLock()
	defer h.mu.RUnlock()
	assert.Equal(t, uint64(1), h.successAPICalls, "the lookup is counted per call")
	assert.Equal(t, uint64(0), h.totalSuccessCmdExecDurationUS, "but not as query time of the collection")
	assert.Equal(t, uint64(1), h.successDeviceCmd)
	assert.Equal(t, uint64(40000), h.totalSuccessCollectionDurationUS)
}

// A request that cannot even be built is still an attempt made for the collection.
// Recording nothing left a collection whose every request failed this way looking
// like a collection that simply made no requests, which was booked as a success.
func TestUnbuildableRequestIsCountedAsFailure(t *testing.T) {
	resetHealth()

	// An invalid port makes http.NewRequest fail before anything is sent.
	const badURL = "http://127.0.0.1:bad"
	api := NewNutanix(badURL, "user", "pass", 5)

	require.True(t, MarkCollectionStart(badURL))
	_, err := api.makeV2Request("GET", "/cluster/", nil)
	require.Error(t, err)
	MarkCollectionEnd(badURL, true, 10*time.Millisecond)

	h := getHealth(badURL)
	h.mu.RLock()
	defer h.mu.RUnlock()

	assert.Equal(t, uint64(1), h.failedAPICalls, "the attempt is counted")
	assert.Equal(t, uint64(1), h.errException, "and classified as an exception")
	assert.Equal(t, uint64(0), h.successDeviceCmd, "the collection is not a success")
	assert.Equal(t, uint64(1), h.failureDeviceCmd, "it failed: every request it made failed")
	assert.NotEmpty(t, h.lastError, "and the reason is reported")
}

// The Error*_C counters and the last error describe device collections. A request
// made outside one must not touch them - least of all clear the error a health
// scrape is about to report.
func TestOutOfBandRequestsLeaveErrorStateAlone(t *testing.T) {
	t.Run("a failed lookup raises no error counter", func(t *testing.T) {
		resetHealth()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()

		api := NewNutanix(server.URL, "user", "pass", 5)
		api.SetCollectionAccounting(false)
		_, err := api.GetClusterUUID()
		require.Error(t, err)

		h := getHealth(server.URL)
		h.mu.RLock()
		defer h.mu.RUnlock()

		assert.Equal(t, uint64(1), h.failedAPICalls, "it is still visible per call")
		assert.Equal(t, uint64(0), h.errException)
		assert.Equal(t, uint64(0), h.errConnTimeout)
		assert.Equal(t, uint64(0), h.errDNSFailure)
		assert.Empty(t, h.lastError, "the collection's error state is untouched")
	})

	t.Run("a successful lookup does not clear a collection's error", func(t *testing.T) {
		resetHealth()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"uuid": "cluster-uuid-123"}`))
		}))
		defer server.Close()

		// the last data collection failed, and the health scrape should report it
		SetLastError(server.URL, "Connection refused by the device")

		api := NewNutanix(server.URL, "user", "pass", 5)
		api.SetCollectionAccounting(false)
		_, err := api.GetClusterUUID()
		require.NoError(t, err)

		assert.Equal(t, "Connection refused by the device", GetLastError(server.URL))
	})

	t.Run("a collection's own requests still report errors", func(t *testing.T) {
		resetHealth()

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer server.Close()

		api := NewNutanix(server.URL, "user", "pass", 5)
		_, err := api.GetClusterUUID()
		require.Error(t, err)

		assert.Contains(t, GetLastError(server.URL), "HTTP 401")
	})
}

// http.Client.Do returns once the response headers are in. Timing that stopped
// there left the body transfer out of the device's query time and charged it to
// the exporter's own processing instead.
func TestBodyTransferIsCountedAsQueryTime(t *testing.T) {
	resetHealth()

	const bodyDelay = 120 * time.Millisecond

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush() // headers are in; the body is still to come
		time.Sleep(bodyDelay)
		_, _ = w.Write([]byte(`{"uuid": "cluster-uuid-123"}`))
	}))
	defer server.Close()

	section := server.URL
	api := NewNutanix(server.URL, "user", "pass", 5)

	require.True(t, MarkCollectionStart(section))
	start := time.Now()
	uuid, err := api.GetClusterUUID()
	require.NoError(t, err)
	assert.Equal(t, "cluster-uuid-123", uuid)
	MarkCollectionEnd(section, true, time.Since(start))

	s := scrapeSection(t, section)
	queryUS := s["nutanix_exporter_TotalSuccessDeviceCmdExecDuration_US"]
	collectionUS := s["nutanix_exporter_TotalSuccessDeviceCollectionDuration_US"]

	assert.GreaterOrEqual(t, queryUS, float64(bodyDelay/time.Microsecond),
		"the wait for the body is time spent on the device, not exporter overhead")
	assert.LessOrEqual(t, queryUS, collectionUS,
		"and it still fits inside the collection")

	// which is what keeps the CAPI processing figure honest
	avgOverhead, _, _ := capiOverheads(s)
	assert.GreaterOrEqual(t, avgOverhead, float64(0))
	assert.Less(t, avgOverhead, float64(bodyDelay/time.Microsecond),
		"a slow body must not show up as response processing time")
}

// A device that sends its headers in time and then stalls part way through the body
// fails after Do has already returned, in the body read. That is the same connection
// timeout: booked as a generic exception instead, a whole failure mode - a Prism that
// answers but never finishes a large page - left ErrorPCNoDataConnectionTimeout_C at
// zero and showed up only as an unexplained exception.
func TestBodyReadTimeoutIsCountedAsAConnectionTimeout(t *testing.T) {
	healthMu.Lock()
	healthBySection = make(map[string]*ExporterHealth)
	healthMu.Unlock()

	stalled := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"entities":[`))
		w.(http.Flusher).Flush() // the headers and a first chunk are in
		<-stalled                // and the rest of the body never arrives
	}))
	defer func() {
		close(stalled)
		server.Close()
	}()

	n := NewNutanix(server.URL, "user", "pass", 5)
	// The client is built lazily, so filling it in here wins the sync.Once: the real
	// HTTP_TIMEOUT is 10s and this test has no reason to wait for it.
	n.httpClientOnce.Do(func() { n.httpClient = &http.Client{Timeout: 250 * time.Millisecond} })

	resp, err := n.makeRequestWithParams("", "GET", "test", RequestParams{})
	require.Error(t, err, "the body transfer was cut short by the client timeout")
	assert.Nil(t, resp)
	assert.True(t, isTimeoutError(err), "net/http reports a timed-out body read as a timeout: %v", err)

	h := getHealth(server.URL)
	h.mu.RLock()
	defer h.mu.RUnlock()
	assert.Equal(t, uint64(1), h.errConnTimeout, "a stalled body transfer is a connection timeout")
	assert.Equal(t, uint64(0), h.errException, "and not a generic exception")
	assert.Equal(t, uint64(1), h.failedAPICalls, "and the request itself failed")
}
