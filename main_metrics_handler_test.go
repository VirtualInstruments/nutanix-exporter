package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// prismStub answers the handful of endpoints a scrape of the cluster collector
// touches. Each test gets its own stub, and the stub's URL doubles as the config
// section and as the health key, so tests never share health state.
func prismStub(t *testing.T, body string) (*httptest.Server, *stubCalls) {
	t.Helper()

	calls := &stubCalls{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, _, _ := r.BasicAuth()
		calls.record(r.Host, user)

		// widen the window in which a concurrent scrape could interfere
		time.Sleep(5 * time.Millisecond)

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)

	return server, calls
}

type stubCalls struct {
	mu    sync.Mutex
	users map[string]int
}

func (c *stubCalls) record(host, user string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.users == nil {
		c.users = make(map[string]int)
	}
	c.users[user]++
}

func (c *stubCalls) seenUsers() map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	seen := make(map[string]int, len(c.users))
	for k, v := range c.users {
		seen[k] = v
	}
	return seen
}

const clusterBody = `{"uuid":"cluster-uuid-1","name":"c1","cluster_external_ipaddress":"10.0.0.1","version":"6.5","num_nodes":3,"stats":{},"usage_stats":{}}`

// clusterOnly builds a section that scrapes the cluster collector and nothing else,
// keeping the test clear of collectors that need a richer stub.
func clusterOnly(host, user, password string) cluster {
	return cluster{
		Host:     host,
		Username: user,
		Password: password,
		Collect: map[string]bool{
			"cluster":            true,
			"hosts":              false,
			"vms":                false,
			"storage_containers": false,
			"snapshots":          false,
			"virtual_disks":      false,
		},
	}
}

// scrapeHealth reads a section's health counters back through the real handler.
func scrapeHealth(t *testing.T, handler http.HandlerFunc, section string) map[string]float64 {
	t.Helper()

	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodGet, "/metrics?health=true&section="+section, nil))
	require.Equal(t, http.StatusOK, rec.Code)

	values := make(map[string]float64)
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, found := strings.Cut(line, " ")
		if !found {
			continue
		}
		if i := strings.Index(name, "{"); i >= 0 {
			name = name[:i]
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			continue
		}
		values[name] = v
	}
	return values
}

func TestMetricsHandlerServesASection(t *testing.T) {
	server, _ := prismStub(t, clusterBody)
	section := server.URL
	handler := metricsHandler(map[string]cluster{section: clusterOnly(server.URL, "user", "pass")})

	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodGet, "/metrics?section="+section, nil))

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "nutanix_cluster")

	health := scrapeHealth(t, handler, section)
	assert.Equal(t, float64(1), health["nutanix_exporter_TotalPollCycles_C"])
	assert.Equal(t, float64(1), health["nutanix_exporter_SuccessDeviceCommand_C"])
	assert.Equal(t, float64(0), health["nutanix_exporter_FailureDeviceCommand_C"])
}

// Each request used to copy its host and credentials into the process-global
// nutanix.url/username/password flags and read them back further down, so two
// sections scraped at once could swap hosts mid-flight. The window between the write
// and the read is narrow, so a swap is unlikely to be observed directly: run this
// under -race, where the unsynchronised access to the globals is reported every time.
func TestMetricsHandlerKeepsSectionsApart(t *testing.T) {
	serverA, callsA := prismStub(t, clusterBody)
	serverB, callsB := prismStub(t, clusterBody)

	sectionA, sectionB := serverA.URL, serverB.URL
	handler := metricsHandler(map[string]cluster{
		sectionA: clusterOnly(serverA.URL, "user-a", "pass-a"),
		sectionB: clusterOnly(serverB.URL, "user-b", "pass-b"),
	})

	const rounds = 15
	var wg sync.WaitGroup
	for i := 0; i < rounds; i++ {
		for _, section := range []string{sectionA, sectionB} {
			wg.Add(1)
			go func(section string) {
				defer wg.Done()
				rec := httptest.NewRecorder()
				handler(rec, httptest.NewRequest(http.MethodGet, "/metrics?section="+section, nil))
			}(section)
		}
	}
	wg.Wait()

	assert.NotContains(t, callsA.seenUsers(), "user-b", "section B's credentials reached section A's host")
	assert.NotContains(t, callsB.seenUsers(), "user-a", "section A's credentials reached section B's host")
	assert.NotEmpty(t, callsA.seenUsers()["user-a"], "section A was never scraped with its own credentials")
	assert.NotEmpty(t, callsB.seenUsers()["user-b"], "section B was never scraped with its own credentials")

	// every poll cycle of a section was served by that section's own host
	for _, section := range []string{sectionA, sectionB} {
		health := scrapeHealth(t, handler, section)
		assert.Equal(t, float64(rounds), health["nutanix_exporter_TotalPollCycles_C"], "section %s", section)
		assert.Zero(t, health["nutanix_exporter_FailureDeviceCommand_C"], "section %s", section)
	}
}

// An overlapping scrape is answered with 503 rather than an empty 200, and the poll
// cycle it could not serve is still recorded.
func TestMetricsHandlerRejectsOverlappingScrapes(t *testing.T) {
	release := make(chan struct{})
	first := make(chan struct{})
	var once sync.Once

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(first) })
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(clusterBody))
	}))
	defer server.Close()

	section := server.URL
	handler := metricsHandler(map[string]cluster{section: clusterOnly(server.URL, "user", "pass")})

	slow := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler(slow, httptest.NewRequest(http.MethodGet, "/metrics?section="+section, nil))
	}()

	<-first // the first scrape is inside its collection

	overlapping := httptest.NewRecorder()
	handler(overlapping, httptest.NewRequest(http.MethodGet, "/metrics?section="+section, nil))
	assert.Equal(t, http.StatusServiceUnavailable, overlapping.Code)
	assert.Contains(t, overlapping.Body.String(), "already in progress")

	close(release)
	<-done
	require.Equal(t, http.StatusOK, slow.Code)

	health := scrapeHealth(t, handler, section)
	assert.Equal(t, float64(2), health["nutanix_exporter_TotalPollCycles_C"], "both scrapes were poll cycles")
	assert.Equal(t, float64(1), health["nutanix_exporter_SuccessDeviceCommand_C"], "only one of them collected")
	assert.Equal(t, float64(1), health["nutanix_exporter_ErrorPCNoDataCollectionStillRunning_C"])

	// (SuccessDeviceCommand_C + FailureDeviceCommand_C) / TotalPollCycles_C stays <= 1
	onTime := (health["nutanix_exporter_SuccessDeviceCommand_C"] + health["nutanix_exporter_FailureDeviceCommand_C"]) /
		health["nutanix_exporter_TotalPollCycles_C"]
	assert.LessOrEqual(t, onTime, float64(1))
}

// A collector that panics used to take the exporter down: the registry runs Describe
// and Collect in goroutines of its own, so the panic reached the top of a goroutine
// nothing was guarding. Now it is contained, and the cycle is booked as the failure
// it is rather than as a clean success.
func TestMetricsHandlerPanicIsAFailedCollection(t *testing.T) {
	// "stats" is asserted to a map by the cluster collector's Describe
	server, _ := prismStub(t, `{"uuid":"cluster-uuid-1","name":"c1","stats":"not-a-map"}`)
	section := server.URL
	handler := metricsHandler(map[string]cluster{section: clusterOnly(server.URL, "user", "pass")})

	rec := httptest.NewRecorder()
	require.NotPanics(t, func() {
		handler(rec, httptest.NewRequest(http.MethodGet, "/metrics?section="+section, nil))
	})
	assert.Equal(t, http.StatusInternalServerError, rec.Code,
		"a panicking collector is reported to the registry, so the scrape fails rather than serving a partial 200")

	health := scrapeHealth(t, handler, section)
	assert.Equal(t, float64(1), health["nutanix_exporter_TotalPollCycles_C"])
	assert.Equal(t, float64(0), health["nutanix_exporter_SuccessDeviceCommand_C"], "a panicking cycle is not a success")
	assert.Equal(t, float64(1), health["nutanix_exporter_FailureDeviceCommand_C"])
}

// one snapshot as Prism returns it; two of these in a page carry the same labels
const snapshotEntity = `{"uuid":"snapshot-uuid-1","snapshot_name":"snap-1","vm_uuid":"vm-uuid-1","created_time":1,` +
	`"vm_create_spec":{"name":"vm-1"}}`

// A failed gather is answered by promhttp with a 500 and no panic at all, which is
// why the handler reads the status back rather than assuming success. A page that
// repeats an entity produces one: the collector publishes the same metric twice and
// the registry refuses the result, while every request to the device succeeded - so
// nothing but the status written tells this cycle apart from a clean one.
func TestMetricsHandlerErrorStatusIsAFailedCollection(t *testing.T) {
	duplicateSnapshots := `{"entities":[` + snapshotEntity + `,` + snapshotEntity + `]}`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/snapshots") {
			_, _ = w.Write([]byte(duplicateSnapshots))
			return
		}
		_, _ = w.Write([]byte(clusterBody))
	}))
	defer server.Close()

	section := server.URL
	conf := clusterOnly(server.URL, "user", "pass")
	conf.Collect["cluster"] = false
	conf.Collect["snapshots"] = true
	handler := metricsHandler(map[string]cluster{section: conf})

	rec := httptest.NewRecorder()
	require.NotPanics(t, func() {
		handler(rec, httptest.NewRequest(http.MethodGet, "/metrics?section="+section, nil))
	})
	require.Equal(t, http.StatusInternalServerError, rec.Code,
		"a gather the registry refused is served as a 500, so the scrape delivered no metrics")

	health := scrapeHealth(t, handler, section)
	assert.Equal(t, float64(1), health["nutanix_exporter_TotalPollCycles_C"])
	assert.Equal(t, float64(0), health["nutanix_exporter_SuccessDeviceCommand_C"],
		"the device answered every request, but the scrape served an error status")
	assert.Equal(t, float64(1), health["nutanix_exporter_FailureDeviceCommand_C"])
}

func TestMetricsHandlerUnknownSectionIsAFailedCollection(t *testing.T) {
	const section = "no-such-section"
	handler := metricsHandler(map[string]cluster{})

	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodGet, "/metrics?section="+section, nil))
	assert.Equal(t, http.StatusNotFound, rec.Code)

	health := scrapeHealth(t, handler, section)
	assert.Equal(t, float64(1), health["nutanix_exporter_TotalPollCycles_C"])
	assert.Equal(t, float64(1), health["nutanix_exporter_FailureDeviceCommand_C"])
}

func TestStatusRecorder(t *testing.T) {
	cases := []struct {
		name  string
		write func(w http.ResponseWriter)
		ok    bool
	}{
		{"nothing written is the implicit 200", func(w http.ResponseWriter) {}, true},
		{"a body without an explicit status", func(w http.ResponseWriter) { _, _ = w.Write([]byte("x")) }, true},
		{"an explicit 200", func(w http.ResponseWriter) { w.WriteHeader(http.StatusOK) }, true},
		{"promhttp's 500 on a failed gather", func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) }, false},
		{"a 503", func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) }, false},
		{"the first status wins", func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusInternalServerError)
			w.WriteHeader(http.StatusOK)
		}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &statusRecorder{ResponseWriter: httptest.NewRecorder()}
			tc.write(rec)
			assert.Equal(t, tc.ok, rec.ok())
		})
	}
}

// routedStub answers each path with whatever route returns for it.
func routedStub(t *testing.T, route func(path string) string) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(route(r.URL.Path)))
	}))
	t.Cleanup(server.Close)
	return server
}

// A NIC worker runs in a goroutine the collector spawns, which is a level deeper than
// safeCollector reaches: a panic there used to kill the exporter outright.
func TestMetricsHandlerNicWorkerPanicIsContained(t *testing.T) {
	const hostsBody = `{"entities":[{"id":"host-id-1","uuid":"host-uuid-1","cluster_uuid":"cluster-uuid-1","name":"h1","hostName":"h1","stats":{},"usageStats":{},"ha_memory_reserved_bytes":1024}],"metadata":{"count":1,"page":1,"endIndex":1,"grandTotalEntities":1,"totalEntities":1,"startIndex":0,"end_index":1,"grand_total_entities":1,"total_entities":1,"start_index":0}}`

	server := routedStub(t, func(path string) string {
		switch {
		case strings.Contains(path, "nics"):
			// the NIC worker asserts "stats" to a map
			return `[{"uuid":"nic-1","stats":"not-a-map"}]`
		case strings.Contains(path, "/hosts"):
			return hostsBody
		default:
			return clusterBody
		}
	})

	section := server.URL
	conf := clusterOnly(server.URL, "user", "pass")
	conf.Collect["hosts"] = true
	conf.Collect["hostnics"] = true
	handler := metricsHandler(map[string]cluster{section: conf})

	rec := httptest.NewRecorder()
	require.NotPanics(t, func() {
		handler(rec, httptest.NewRequest(http.MethodGet, "/metrics?section="+section, nil))
	})
	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	health := scrapeHealth(t, handler, section)
	assert.Equal(t, float64(1), health["nutanix_exporter_TotalPollCycles_C"])
	assert.Equal(t, float64(0), health["nutanix_exporter_SuccessDeviceCommand_C"], "the exporter survived, and said the cycle failed")
	assert.Equal(t, float64(1), health["nutanix_exporter_FailureDeviceCommand_C"])
}

// A write that fails part-way leaves the status at 200 while delivering nothing.
func TestStatusRecorderTracksWriteErrors(t *testing.T) {
	rec := &statusRecorder{ResponseWriter: failingWriter{httptest.NewRecorder()}}

	_, err := rec.Write([]byte("metrics"))
	require.Error(t, err)
	assert.Equal(t, http.StatusOK, rec.status, "the status still looks fine")
	assert.False(t, rec.ok(), "but nothing reached the client, so the scrape did not succeed")
}

type failingWriter struct {
	http.ResponseWriter
}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("client hung up")
}
