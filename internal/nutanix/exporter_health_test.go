package nutanix

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// resetHealth clears the per-section health state shared by these tests.
func resetHealth() {
	healthMu.Lock()
	healthBySection = make(map[string]*ExporterHealth)
	healthMu.Unlock()
}

// scrapeSection returns the health metrics of one section keyed by metric name,
// as a Prometheus scrape would see them.
func scrapeSection(t *testing.T, section string) map[string]float64 {
	t.Helper()

	ch := make(chan prometheus.Metric, 64)
	NewExporterHealthCollector(section, "uuid", "cluster-uuid").Collect(ch)
	close(ch)

	values := make(map[string]float64)
	for m := range ch {
		var pb dto.Metric
		require.NoError(t, m.Write(&pb))

		desc := m.Desc().String()
		const marker = `fqName: "`
		i := strings.Index(desc, marker)
		require.GreaterOrEqual(t, i, 0, "descriptor without fqName: %s", desc)
		name := desc[i+len(marker):]
		name = name[:strings.Index(name, `"`)]

		switch {
		case pb.Counter != nil:
			values[name] = pb.Counter.GetValue()
		case pb.Gauge != nil:
			values[name] = pb.Gauge.GetValue()
		}
	}
	return values
}

// capiOverheads derives the three CAPI collection health metrics that regressed:
// average response processing duration, average failed response processing
// duration, and percent of collections completed on time.
func capiOverheads(s map[string]float64) (avgOverhead, avgFailureOverhead, pctOnTime float64) {
	successCmd := s["nutanix_exporter_SuccessDeviceCommand_C"]
	failureCmd := s["nutanix_exporter_FailureDeviceCommand_C"]
	polls := s["nutanix_exporter_TotalPollCycles_C"]
	query := s["nutanix_exporter_TotalSuccessDeviceCmdExecDuration_US"] + s["nutanix_exporter_TotalFailureDeviceCmdExecDuration_US"]
	collection := s["nutanix_exporter_TotalSuccessDeviceCollectionDuration_US"] + s["nutanix_exporter_TotalFailureDeviceCollectionDuration_US"]

	if successCmd+failureCmd > 0 {
		avgOverhead = (collection - query) / (successCmd + failureCmd)
	}
	if failureCmd > 0 {
		avgFailureOverhead = (s["nutanix_exporter_TotalFailureDeviceCollectionDuration_US"] - s["nutanix_exporter_TotalFailureDeviceCmdExecDuration_US"]) / failureCmd
	}
	if polls > 0 {
		pctOnTime = (successCmd + failureCmd) / polls
	}
	return avgOverhead, avgFailureOverhead, pctOnTime
}

func TestExporterHealthCollector(t *testing.T) {
	resetHealth()

	collector := NewExporterHealthCollector("test-section", "test-uuid", "test-cluster-uuid")

	// Test Describe
	descCh := make(chan *prometheus.Desc, 32)
	collector.Describe(descCh)
	close(descCh)

	descs := make([]*prometheus.Desc, 0)
	for desc := range descCh {
		descs = append(descs, desc)
	}

	// Should have one descriptor per health metric, including coll_errors
	assert.Len(t, descs, len(healthDescs))

	// Test Collect with initial values (no error set, so coll_errors is not emitted)
	metricCh := make(chan prometheus.Metric, 32)
	collector.Collect(metricCh)
	close(metricCh)

	metrics := make([]prometheus.Metric, 0)
	for metric := range metricCh {
		metrics = append(metrics, metric)
	}

	assert.Len(t, metrics, len(healthDescs)-1)

	// Verify all metrics have correct descriptors
	for _, metric := range metrics {
		desc := metric.Desc()
		assert.NotNil(t, desc)
		assert.Contains(t, desc.String(), "nutanix_exporter_")
	}
}

func TestMarkCollectionStart(t *testing.T) {
	resetHealth()

	section := "test-section"

	// First collection should start successfully
	started := MarkCollectionStart(section)
	assert.True(t, started)

	// Second collection should fail (already active)
	started = MarkCollectionStart(section)
	assert.False(t, started)

	h := getHealth(section)
	h.mu.RLock()
	// The overlap is counted as an error and as a poll cycle that completed no
	// collection, so it lowers percent-collections-completed-on-time.
	assert.Equal(t, uint64(1), h.errCollectionStillRunning)
	assert.Equal(t, uint64(1), h.totalPollCycles)
	assert.Equal(t, uint64(0), h.successDeviceCmd)
	h.mu.RUnlock()
}

func TestMarkCollectionEnd(t *testing.T) {
	resetHealth()

	section := "test-section"

	// Start a collection
	MarkCollectionStart(section)

	// End with success
	duration := 100 * time.Millisecond
	MarkCollectionEnd(section, true, duration)

	h := getHealth(section)
	h.mu.RLock()
	assert.False(t, h.collectionActive)
	assert.Equal(t, uint64(1), h.successDeviceCmd)
	assert.Equal(t, uint64(100000), h.totalSuccessCollectionDurationUS) // 100ms in microseconds
	assert.Equal(t, uint64(1), h.successfulPCCallNoErrors)
	assert.Equal(t, uint64(0), h.failedCollections)
	assert.Equal(t, uint64(1), h.totalPollCycles)
	h.mu.RUnlock()

	// Test failure case
	MarkCollectionStart(section)
	MarkCollectionEnd(section, false, duration)

	h.mu.RLock()
	assert.Equal(t, uint64(1), h.failedCollections)
	assert.Equal(t, uint64(1), h.failureDeviceCmd)
	assert.Equal(t, uint64(100000), h.totalFailureCollectionDurationUS)
	assert.Equal(t, uint64(2), h.totalPollCycles)
	h.mu.RUnlock()
}

func TestMarkCollectionEndIgnoresUnopenedCollection(t *testing.T) {
	resetHealth()

	section := "test-section"
	MarkCollectionEnd(section, true, time.Second)

	h := getHealth(section)
	h.mu.RLock()
	defer h.mu.RUnlock()
	assert.Equal(t, uint64(0), h.totalPollCycles)
	assert.Equal(t, uint64(0), h.successDeviceCmd)
	assert.Equal(t, uint64(0), h.totalSuccessCollectionDurationUS)
}

func TestMarkCollectionEndWithParallelCalls(t *testing.T) {
	resetHealth()

	section := "test-section"

	// Simulate parallel API calls:
	// - 10 API calls, each taking 100ms, all overlapping in the same 100ms window
	// - Summing their durations would give 1000ms, more than the collection itself,
	//   so query time is the union of their windows: 100ms
	// - Wall clock is 150ms, so 50ms was response processing
	MarkCollectionStart(section)

	base := time.Now()
	for i := 0; i < 10; i++ {
		MarkCmdSuccess(section, base, base.Add(100*time.Millisecond))
	}

	MarkCollectionEnd(section, true, 150*time.Millisecond)

	h := getHealth(section)
	h.mu.RLock()
	defer h.mu.RUnlock()

	assert.Equal(t, uint64(10), h.successAPICalls)
	assert.Equal(t, uint64(1), h.successDeviceCmd, "one device command per poll cycle, not per request")
	assert.Equal(t, uint64(100000), h.totalSuccessCmdExecDurationUS, "parallel requests are counted once")
	assert.Equal(t, uint64(150000), h.totalSuccessCollectionDurationUS)
	assert.GreaterOrEqual(t, h.totalSuccessCollectionDurationUS, h.totalSuccessCmdExecDurationUS,
		"collection duration must cover query time so the derived overhead cannot be negative")
}

func TestMarkCollectionEndWithSequentialCalls(t *testing.T) {
	resetHealth()

	section := "test-section"

	// Simulate sequential API calls:
	// - 5 API calls, each 50ms, back to back -> 250ms of query time
	// - Wall clock 300ms, so 50ms was response processing
	MarkCollectionStart(section)

	base := time.Now()
	for i := 0; i < 5; i++ {
		start := base.Add(time.Duration(i) * 50 * time.Millisecond)
		MarkCmdSuccess(section, start, start.Add(50*time.Millisecond))
	}

	MarkCollectionEnd(section, true, 300*time.Millisecond)

	h := getHealth(section)
	h.mu.RLock()
	defer h.mu.RUnlock()

	assert.Equal(t, uint64(250000), h.totalSuccessCmdExecDurationUS)
	assert.Equal(t, uint64(300000), h.totalSuccessCollectionDurationUS)
	assert.GreaterOrEqual(t, h.totalSuccessCollectionDurationUS, h.totalSuccessCmdExecDurationUS)
}

// A collection that overruns its own window cannot report more query time than
// collection time: the query time is clipped to the collection.
func TestQueryTimeClippedToCollectionWindow(t *testing.T) {
	resetHealth()

	section := "test-section"

	MarkCollectionStart(section)
	base := time.Now()
	MarkCmdSuccess(section, base.Add(-time.Minute), base.Add(time.Minute))
	MarkCollectionEnd(section, true, 10*time.Millisecond)

	h := getHealth(section)
	h.mu.RLock()
	defer h.mu.RUnlock()
	assert.Equal(t, uint64(10000), h.totalSuccessCollectionDurationUS)
	assert.LessOrEqual(t, h.totalSuccessCmdExecDurationUS, h.totalSuccessCollectionDurationUS)
}

func TestMarkCmdSuccess(t *testing.T) {
	resetHealth()

	section := "test-section"
	start := time.Now()

	// Outside a collection the request is only counted as a raw API request
	MarkCmdSuccess(section, start, start.Add(50*time.Millisecond))

	h := getHealth(section)
	h.mu.RLock()
	assert.Equal(t, uint64(1), h.successAPICalls)
	assert.Equal(t, uint64(0), h.successDeviceCmd, "a single request is not a device command")
	assert.Equal(t, uint64(0), h.totalSuccessCmdExecDurationUS, "no collection is open to book the time against")
	h.mu.RUnlock()

	// Inside a collection its time is booked when the collection ends
	MarkCollectionStart(section)
	inner := time.Now()
	MarkCmdSuccess(section, inner, inner.Add(50*time.Millisecond))
	MarkCollectionEnd(section, true, 80*time.Millisecond)

	h.mu.RLock()
	defer h.mu.RUnlock()
	assert.Equal(t, uint64(2), h.successAPICalls)
	assert.Equal(t, uint64(50000), h.totalSuccessCmdExecDurationUS)
	assert.Equal(t, uint64(80000), h.totalSuccessCollectionDurationUS)
}

func TestMarkCmdFailure(t *testing.T) {
	resetHealth()

	section := "test-section"
	start := time.Now()

	MarkCmdFailure(section, start, start.Add(75*time.Millisecond))

	h := getHealth(section)
	h.mu.RLock()
	assert.Equal(t, uint64(1), h.failedAPICalls)
	assert.Equal(t, uint64(0), h.failureDeviceCmd, "a single failed request is not a failed collection")
	assert.Equal(t, uint64(0), h.totalFailureCmdExecDurationUS)
	h.mu.RUnlock()
}

// Regression for the negative "Avg Failed Response Processing Duration": failed
// request time used to land in TotalFailureDeviceCmdExecDuration_US while
// TotalFailureDeviceCollectionDuration_US stayed at zero, so CAPI derived a
// negative overhead whenever any API call failed.
func TestFailedRequestsInSuccessfulCollectionKeepBucketsConsistent(t *testing.T) {
	resetHealth()

	section := "test-section"

	for cycle := 0; cycle < 3; cycle++ {
		MarkCollectionStart(section)
		base := time.Now()
		for i := 0; i < 20; i++ {
			MarkCmdSuccess(section, base, base.Add(50*time.Millisecond))
		}
		// endpoints the simulator answers with HTTP 404
		for i := 0; i < 3; i++ {
			MarkCmdFailure(section, base, base.Add(30*time.Millisecond))
		}
		MarkCollectionEnd(section, true, 200*time.Millisecond)
	}

	s := scrapeSection(t, section)
	avgOverhead, avgFailureOverhead, pctOnTime := capiOverheads(s)

	assert.Equal(t, float64(0), s["nutanix_exporter_FailureDeviceCommand_C"],
		"no collection failed, so the failure bucket must stay empty")
	assert.Equal(t, float64(0), s["nutanix_exporter_TotalFailureDeviceCmdExecDuration_US"],
		"failed request time belongs to the collection that issued it")
	assert.Equal(t, float64(0), s["nutanix_exporter_TotalFailureDeviceCollectionDuration_US"])
	assert.Equal(t, float64(9), s["nutanix_exporter_FailedAPICalls_C"],
		"the failed requests are still visible as diagnostics")
	assert.Equal(t, float64(0), s["nutanix_exporter_SuccessfulPCCallNoErrors_C"],
		"a collection with failed requests is not error free")

	assert.GreaterOrEqual(t, avgOverhead, float64(0))
	assert.GreaterOrEqual(t, avgFailureOverhead, float64(0))
	assert.Equal(t, float64(1), pctOnTime)
}

// Regression for the negative "Avg Response Processing Duration": failing calls
// fan out in parallel, so their summed duration exceeded the collection's wall
// clock and was never attributed to any collection bucket.
func TestOverheadStaysNonNegativeWithParallelFailures(t *testing.T) {
	resetHealth()

	section := "test-section"

	MarkCollectionStart(section)
	base := time.Now()
	for i := 0; i < 4; i++ {
		MarkCmdSuccess(section, base, base.Add(120*time.Millisecond))
	}
	// 60 per-VM NIC calls answered with 404, 25ms each, 10 at a time
	for i := 0; i < 60; i++ {
		start := base.Add(time.Duration(i/10) * 25 * time.Millisecond)
		MarkCmdFailure(section, start, start.Add(25*time.Millisecond))
	}
	MarkCollectionEnd(section, true, 700*time.Millisecond)

	s := scrapeSection(t, section)
	avgOverhead, avgFailureOverhead, _ := capiOverheads(s)

	assert.GreaterOrEqual(t, avgOverhead, float64(0))
	assert.GreaterOrEqual(t, avgFailureOverhead, float64(0))
	assert.LessOrEqual(t, s["nutanix_exporter_TotalSuccessDeviceCmdExecDuration_US"],
		s["nutanix_exporter_TotalSuccessDeviceCollectionDuration_US"])
}

// A collection where every request failed is a failed collection, and its own
// query and collection durations stay consistent.
func TestCollectionWithOnlyFailedRequestsCountsAsFailure(t *testing.T) {
	resetHealth()

	section := "test-section"

	MarkCollectionStart(section)
	base := time.Now()
	for i := 0; i < 5; i++ {
		MarkCmdFailure(section, base, base.Add(40*time.Millisecond))
	}
	MarkCollectionEnd(section, true, 60*time.Millisecond)

	s := scrapeSection(t, section)
	_, avgFailureOverhead, pctOnTime := capiOverheads(s)

	assert.Equal(t, float64(1), s["nutanix_exporter_FailureDeviceCommand_C"])
	assert.Equal(t, float64(1), s["nutanix_exporter_FailedCollections_C"])
	assert.Equal(t, float64(0), s["nutanix_exporter_SuccessDeviceCommand_C"])
	assert.Equal(t, float64(40000), s["nutanix_exporter_TotalFailureDeviceCmdExecDuration_US"])
	assert.Equal(t, float64(60000), s["nutanix_exporter_TotalFailureDeviceCollectionDuration_US"])
	assert.Equal(t, float64(20000), avgFailureOverhead)
	assert.Equal(t, float64(1), pctOnTime)
}

// Regression for the negative overhead seen by the all-sections health endpoint:
// it takes no collection lock, so it used to observe query time whose collection
// duration had not been booked yet.
func TestScrapeDuringCollectionSeesWholeCyclesOnly(t *testing.T) {
	resetHealth()

	section := "test-section"

	// one completed cycle
	MarkCollectionStart(section)
	base := time.Now()
	for i := 0; i < 20; i++ {
		MarkCmdSuccess(section, base, base.Add(50*time.Millisecond))
	}
	MarkCollectionEnd(section, true, 1200*time.Millisecond)

	afterCycle := scrapeSection(t, section)

	// second cycle still running when the health endpoint is scraped
	MarkCollectionStart(section)
	mid := time.Now()
	for i := 0; i < 20; i++ {
		MarkCmdSuccess(section, mid, mid.Add(50*time.Millisecond))
	}
	during := scrapeSection(t, section)

	for _, name := range []string{
		"nutanix_exporter_SuccessDeviceCommand_C",
		"nutanix_exporter_TotalSuccessDeviceCmdExecDuration_US",
		"nutanix_exporter_TotalSuccessDeviceCollectionDuration_US",
		"nutanix_exporter_TotalPollCycles_C",
	} {
		assert.Equal(t, afterCycle[name], during[name], "%s must not move mid-collection", name)
	}

	avgOverhead, _, _ := capiOverheads(during)
	assert.GreaterOrEqual(t, avgOverhead, float64(0))

	MarkCollectionEnd(section, true, 1200*time.Millisecond)
}

// Regression for "% Collections Completed on Time" climbing past 1: the device
// command counters used to count every HTTP request against one poll cycle.
func TestPercentCollectionsCompletedOnTimeStaysBounded(t *testing.T) {
	resetHealth()

	section := "test-section"

	for cycle := 0; cycle < 5; cycle++ {
		MarkCollectionStart(section)
		base := time.Now()
		for i := 0; i < 30; i++ {
			MarkCmdSuccess(section, base, base.Add(10*time.Millisecond))
		}
		MarkCollectionEnd(section, true, 100*time.Millisecond)

		s := scrapeSection(t, section)
		_, _, pctOnTime := capiOverheads(s)
		assert.Equal(t, float64(1), pctOnTime, "every poll cycle completed its collection")
	}

	// A poll cycle that arrives while the previous collection is still running did
	// not complete on time, and pulls the ratio below 1.
	MarkCollectionStart(section)
	assert.False(t, MarkCollectionStart(section))

	s := scrapeSection(t, section)
	_, _, pctOnTime := capiOverheads(s)
	assert.Less(t, pctOnTime, float64(1))
	assert.Greater(t, pctOnTime, float64(0))

	MarkCollectionEnd(section, true, 100*time.Millisecond)
}

func TestUnionDurationUS(t *testing.T) {
	base := time.Now()
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

	tests := []struct {
		name     string
		in       []requestInterval
		lo, hi   time.Time
		expectUS uint64
	}{
		{"empty", nil, base, at(100), 0},
		{"single", []requestInterval{{at(10), at(30)}}, base, at(100), 20000},
		{"disjoint", []requestInterval{{at(0), at(10)}, {at(20), at(30)}}, base, at(100), 20000},
		{"overlapping", []requestInterval{{at(0), at(20)}, {at(10), at(30)}}, base, at(100), 30000},
		{"identical", []requestInterval{{at(0), at(10)}, {at(0), at(10)}, {at(0), at(10)}}, base, at(100), 10000},
		{"contained", []requestInterval{{at(0), at(50)}, {at(10), at(20)}}, base, at(100), 50000},
		{"clipped", []requestInterval{{at(-50), at(150)}}, base, at(100), 100000},
		{"outside window", []requestInterval{{at(200), at(300)}}, base, at(100), 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expectUS, unionDurationUS(tc.in, tc.lo, tc.hi))
		})
	}
}

func TestTrackedIntervalsAreMerged(t *testing.T) {
	resetHealth()

	section := "test-section"
	MarkCollectionStart(section)

	base := time.Now()
	for i := 0; i < 4*maxTrackedIntervals; i++ {
		MarkCmdSuccess(section, base, base.Add(100*time.Millisecond))
	}

	h := getHealth(section)
	h.mu.RLock()
	tracked := len(h.inFlightIntervals)
	h.mu.RUnlock()
	assert.LessOrEqual(t, tracked, 2*maxTrackedIntervals, "overlapping windows must collapse")

	MarkCollectionEnd(section, true, 150*time.Millisecond)

	h.mu.RLock()
	defer h.mu.RUnlock()
	assert.Equal(t, uint64(100000), h.totalSuccessCmdExecDurationUS)
}

func TestIncConnTimeout(t *testing.T) {
	resetHealth()

	section := "test-section"

	IncConnTimeout(section)

	h := getHealth(section)
	h.mu.RLock()
	assert.Equal(t, uint64(1), h.errConnTimeout)
	h.mu.RUnlock()
}

func TestIncDNSFailure(t *testing.T) {
	resetHealth()

	section := "test-section"

	IncDNSFailure(section)

	h := getHealth(section)
	h.mu.RLock()
	assert.Equal(t, uint64(1), h.errDNSFailure)
	h.mu.RUnlock()
}

func TestIncException(t *testing.T) {
	resetHealth()

	section := "test-section"

	IncException(section)

	h := getHealth(section)
	h.mu.RLock()
	assert.Equal(t, uint64(1), h.errException)
	h.mu.RUnlock()
}

func TestConcurrentAccess(t *testing.T) {
	resetHealth()

	section := "test-section"
	numGoroutines := 10
	numOperations := 100

	var wg sync.WaitGroup

	MarkCollectionStart(section)
	base := time.Now()

	// Test concurrent MarkCmdSuccess calls
	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := 0; j < numOperations; j++ {
				start := base.Add(time.Duration(j) * time.Millisecond)
				MarkCmdSuccess(section, start, start.Add(time.Millisecond))
			}
		}(i)
	}

	wg.Wait()
	MarkCollectionEnd(section, true, time.Duration(numOperations)*time.Millisecond)

	// Verify final count
	h := getHealth(section)
	h.mu.RLock()
	defer h.mu.RUnlock()
	expectedCount := uint64(numGoroutines * numOperations)
	assert.Equal(t, expectedCount, h.successAPICalls)
	assert.Equal(t, uint64(1), h.successDeviceCmd)
	// The workers cover the same 100ms window, so query time is that window, once
	// (clipped to the collection, which opened a moment before the window began).
	assert.InDelta(t, numOperations*1000, h.totalSuccessCmdExecDurationUS, 1000)
}

func TestMultipleSections(t *testing.T) {
	resetHealth()

	section1 := "section1"
	section2 := "section2"
	now := time.Now()

	// Test that different sections have independent health states
	MarkCmdSuccess(section1, now, now.Add(time.Millisecond))
	MarkCmdFailure(section2, now, now.Add(time.Millisecond))

	h1 := getHealth(section1)
	h2 := getHealth(section2)

	h1.mu.RLock()
	h2.mu.RLock()

	assert.Equal(t, uint64(1), h1.successAPICalls)
	assert.Equal(t, uint64(0), h1.failedAPICalls)
	assert.Equal(t, uint64(0), h2.successAPICalls)
	assert.Equal(t, uint64(1), h2.failedAPICalls)

	h1.mu.RUnlock()
	h2.mu.RUnlock()
}

func TestGetHealth(t *testing.T) {
	resetHealth()

	section := "test-section"

	// First call should create new health instance
	h1 := getHealth(section)
	assert.NotNil(t, h1)

	// Second call should return same instance
	h2 := getHealth(section)
	assert.Equal(t, h1, h2)

	// Different section should return different instance
	h3 := getHealth("different-section")
	assert.NotNil(t, h3)

	// Test that instances are valid
	assert.NotNil(t, h1)
	assert.NotNil(t, h3)
}

func TestSetLastError(t *testing.T) {
	resetHealth()

	section := "test-error-section"

	// Initially no error
	err := GetLastError(section)
	assert.Empty(t, err)

	// Set an error
	SetLastError(section, "Authentication failed (HTTP 401)")
	err = GetLastError(section)
	assert.Equal(t, "Authentication failed (HTTP 401)", err)

	// Clear the error
	ClearLastError(section)
	err = GetLastError(section)
	assert.Empty(t, err)
}

func TestCollErrorMetricEmission(t *testing.T) {
	resetHealth()

	section := "test-coll-error-section"
	collector := NewExporterHealthCollector(section, "test-uuid", "test-cluster-uuid")

	countMetrics := func() int {
		metricCh := make(chan prometheus.Metric, 32)
		collector.Collect(metricCh)
		close(metricCh)

		count := 0
		for range metricCh {
			count++
		}
		return count
	}

	withoutError := len(healthDescs) - 1

	assert.Equal(t, withoutError, countMetrics(), "coll_errors is not emitted without an error")

	SetLastError(section, "Test error message")
	assert.Equal(t, withoutError+1, countMetrics(), "coll_errors is emitted with an error")

	ClearLastError(section)
	assert.Equal(t, withoutError, countMetrics(), "coll_errors is dropped again once cleared")
}

func TestAllSectionsHealthCollector(t *testing.T) {
	resetHealth()

	MarkCollectionStart("section1")
	MarkCollectionEnd("section1", true, 100*time.Millisecond)
	MarkCollectionStart("section2")
	MarkCollectionEnd("section2", false, 200*time.Millisecond)

	ch := make(chan prometheus.Metric, 128)
	NewAllSectionsHealthCollector().Collect(ch)
	close(ch)

	perSection := make(map[string]int)
	for m := range ch {
		var pb dto.Metric
		require.NoError(t, m.Write(&pb))
		for _, l := range pb.GetLabel() {
			if l.GetName() == "section" {
				perSection[l.GetValue()]++
			}
		}
	}

	assert.Equal(t, len(healthDescs)-1, perSection["section1"])
	assert.Equal(t, len(healthDescs)-1, perSection["section2"])
}

// A health scrape's cluster UUID lookup is not part of any device collection. If a
// data collection for the same section happens to be running, that lookup must not
// lend it query time, decide whether it failed, or clear its error-free flag.
func TestOutOfBandRequestsStayOutOfCollectionAccounting(t *testing.T) {
	t.Run("time and error-free flag are untouched", func(t *testing.T) {
		resetHealth()
		section := "test-section"

		MarkCollectionStart(section)
		base := time.Now()
		MarkCmdSuccess(section, base, base.Add(30*time.Millisecond))
		// health scrape resolving the cluster UUID, and failing at it
		MarkCmdOutOfBand(section, base, base.Add(90*time.Millisecond), false)
		MarkCollectionEnd(section, true, 100*time.Millisecond)

		h := getHealth(section)
		h.mu.RLock()
		defer h.mu.RUnlock()
		assert.Equal(t, uint64(30000), h.totalSuccessCmdExecDurationUS, "the lookup's 90ms must not be booked as collection query time")
		assert.Equal(t, uint64(1), h.successfulPCCallNoErrors, "a failed lookup elsewhere does not make this collection faulty")
		assert.Equal(t, uint64(1), h.successAPICalls)
		assert.Equal(t, uint64(1), h.failedAPICalls, "the lookup is still visible per call")
	})

	t.Run("cannot rescue an all-failed collection", func(t *testing.T) {
		resetHealth()
		section := "test-section"

		MarkCollectionStart(section)
		base := time.Now()
		for i := 0; i < 4; i++ {
			MarkCmdFailure(section, base, base.Add(20*time.Millisecond))
		}
		// health scrape whose lookup happens to succeed
		MarkCmdOutOfBand(section, base, base.Add(5*time.Millisecond), true)
		MarkCollectionEnd(section, true, 60*time.Millisecond)

		h := getHealth(section)
		h.mu.RLock()
		defer h.mu.RUnlock()
		assert.Equal(t, uint64(1), h.failureDeviceCmd, "every request of the collection failed")
	})

	t.Run("no collection open", func(t *testing.T) {
		resetHealth()
		section := "test-section"

		base := time.Now()
		MarkCmdOutOfBand(section, base, base.Add(10*time.Millisecond), true)

		h := getHealth(section)
		h.mu.RLock()
		defer h.mu.RUnlock()
		assert.Equal(t, uint64(1), h.successAPICalls)
		assert.Equal(t, uint64(0), h.totalPollCycles)
		assert.Equal(t, uint64(0), h.successDeviceCmd)
	})
}
