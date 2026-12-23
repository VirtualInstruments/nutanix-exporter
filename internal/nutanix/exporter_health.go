package nutanix

import (
	"sort"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// requestInterval is the wall-clock window of a single HTTP request to Prism.
type requestInterval struct {
	start time.Time
	end   time.Time
}

// maxTrackedIntervals bounds the per-collection request windows kept in memory
// before they are merged. Merging is amortised by raising the threshold to twice
// the merged length, so a collection issuing one request per VM stays cheap.
const maxTrackedIntervals = 1024

// ExporterHealth keeps exporter self-health counters and durations for one section.
//
// # Accounting model
//
// CAPI reads these counters with "device command" meaning one collection of the
// device for one poll cycle, not one HTTP request. Every quantity its collection
// health formulas divide therefore has to move in lockstep: a completed
// collection advances exactly one of the success/failure triples
// (DeviceCommand_C, DeviceCmdExecDuration_US, DeviceCollectionDuration_US).
//
// Within a single collection:
//
//	DeviceCollectionDuration_US = wall-clock duration of the collection
//	DeviceCmdExecDuration_US    = wall-clock time that collection spent waiting on
//	                              the device, i.e. the union of its request windows
//	                              clipped to the collection. Requests run up to
//	                              maxParallelRequests at a time, so summing request
//	                              durations would exceed the collection itself.
//
// Collection >= query holds by construction, so the response processing overhead
// CAPI derives as (collection - query) can never be negative. Failed requests are
// part of the same union, so their time is never left unattributed.
//
// Only MarkCollectionEnd advances the exported collection counters, and it does so
// under the lock, so a health scrape landing in the middle of a collection sees
// whole poll cycles only - never a query duration whose collection duration has
// not been booked yet.
//
// Individual HTTP requests are counted in apiRequests*, which are diagnostics and
// take no part in the CAPI formulas.
type ExporterHealth struct {
	mu sync.RWMutex

	// error counters (monotonic)
	errConnTimeout            uint64
	errCollectionStillRunning uint64
	errException              uint64
	errDNSFailure             uint64

	// per-collection counters (monotonic), one increment per completed collection
	successDeviceCmd         uint64
	failureDeviceCmd         uint64
	totalPollCycles          uint64
	successfulPCCallNoErrors uint64
	failedCollections        uint64

	// per-collection durations (microseconds, totals)
	totalSuccessCmdExecDurationUS    uint64
	totalFailureCmdExecDurationUS    uint64
	totalSuccessCollectionDurationUS uint64
	totalFailureCollectionDurationUS uint64

	// raw HTTP request counters (diagnostics only)
	successAPICalls uint64
	failedAPICalls  uint64

	// in-flight collection state, never exported
	collectionActive    bool
	collectionStartedAt time.Time
	inFlightIntervals   []requestInterval
	inFlightMergeAt     int
	inFlightSuccessReq  uint64
	inFlightFailureReq  uint64

	// Detailed error message for CAPI reporting
	lastError string

	// Actual Nutanix cluster UUID (retrieved from API)
	// This is used for proper metric labeling instead of the section URL
	clusterUUID string
}

// healthBySection keeps one health state per configuration/section
var (
	healthMu        sync.RWMutex
	healthBySection = map[string]*ExporterHealth{}
)

func getHealth(section string) *ExporterHealth {
	healthMu.Lock()
	defer healthMu.Unlock()
	h, ok := healthBySection[section]
	if !ok {
		h = &ExporterHealth{}
		healthBySection[section] = h
	}
	return h
}

// Exposed Prometheus descriptors - all include cluster_uuid, uuid, and section labels
var (
	descErrConnTimeout                   = prometheus.NewDesc("nutanix_exporter_ErrorPCNoDataConnectionTimeout_C", "Exporter: connection timeouts encountered while calling Prism API", []string{"cluster_uuid", "uuid", "section"}, nil)
	descErrCollectionStillRunning        = prometheus.NewDesc("nutanix_exporter_ErrorPCNoDataCollectionStillRunning_C", "Exporter: poll cycles skipped because the previous collection was still running", []string{"cluster_uuid", "uuid", "section"}, nil)
	descErrException                     = prometheus.NewDesc("nutanix_exporter_ErrorPCNoDataException_C", "Exporter: generic errors while calling Prism API", []string{"cluster_uuid", "uuid", "section"}, nil)
	descErrDNSFailure                    = prometheus.NewDesc("nutanix_exporter_ErrorPCNoDataDNSLookupFailure_C", "Exporter: DNS lookup failures", []string{"cluster_uuid", "uuid", "section"}, nil)
	descSuccessDeviceCmd                 = prometheus.NewDesc("nutanix_exporter_SuccessDeviceCommand_C", "Exporter: collections completed successfully (one device command per poll cycle, not per HTTP request)", []string{"cluster_uuid", "uuid", "section"}, nil)
	descTotalSuccessCmdExecDurationUS    = prometheus.NewDesc("nutanix_exporter_TotalSuccessDeviceCmdExecDuration_US", "Exporter: time successful collections spent waiting on the Prism API (microseconds); union of their request windows, so always <= TotalSuccessDeviceCollectionDuration_US", []string{"cluster_uuid", "uuid", "section"}, nil)
	descTotalSuccessCollectionDurationUS = prometheus.NewDesc("nutanix_exporter_TotalSuccessDeviceCollectionDuration_US", "Exporter: total wall-clock duration of successful collections (microseconds). Query time plus processing overhead (response parsing, metric formatting, etc.). Always >= TotalSuccessDeviceCmdExecDuration_US.", []string{"cluster_uuid", "uuid", "section"}, nil)
	descFailureDeviceCmd                 = prometheus.NewDesc("nutanix_exporter_FailureDeviceCommand_C", "Exporter: collections that failed (one device command per poll cycle, not per HTTP request)", []string{"cluster_uuid", "uuid", "section"}, nil)
	descTotalFailureCmdExecDurationUS    = prometheus.NewDesc("nutanix_exporter_TotalFailureDeviceCmdExecDuration_US", "Exporter: time failed collections spent waiting on the Prism API (microseconds); union of their request windows, so always <= TotalFailureDeviceCollectionDuration_US", []string{"cluster_uuid", "uuid", "section"}, nil)
	descTotalFailureCollectionDurationUS = prometheus.NewDesc("nutanix_exporter_TotalFailureDeviceCollectionDuration_US", "Exporter: total wall-clock duration of failed collections (microseconds). Query time plus processing overhead. Always >= TotalFailureDeviceCmdExecDuration_US.", []string{"cluster_uuid", "uuid", "section"}, nil)
	descTotalPollCycles                  = prometheus.NewDesc("nutanix_exporter_TotalPollCycles_C", "Exporter: poll cycles seen (cumulative). Counts every collection request, including those skipped because the previous collection was still running, so SuccessDeviceCommand_C + FailureDeviceCommand_C <= TotalPollCycles_C.", []string{"cluster_uuid", "uuid", "section"}, nil)
	descSuccessfulPCCallNoErrors         = prometheus.NewDesc("nutanix_exporter_SuccessfulPCCallNoErrors_C", "Exporter: collections that completed with no failed API request", []string{"cluster_uuid", "uuid", "section"}, nil)
	descFailedCollections                = prometheus.NewDesc("nutanix_exporter_FailedCollections_C", "Exporter: failed collection attempts", []string{"cluster_uuid", "uuid", "section"}, nil)
	// Per-call counters, for diagnostics; not part of the CAPI collection health formulas.
	// Named after the same counters in translator-otel/restapi-receiver-common, which the
	// v4 receiver exports as restapi_receiver_SuccessAPICalls_C / _FailedAPICalls_C.
	descSuccessAPICalls = prometheus.NewDesc("nutanix_exporter_SuccessAPICalls_C", "Exporter: individual successful HTTP requests to the Prism API (diagnostic; a collection issues many)", []string{"cluster_uuid", "uuid", "section"}, nil)
	descFailedAPICalls  = prometheus.NewDesc("nutanix_exporter_FailedAPICalls_C", "Exporter: individual failed HTTP requests to the Prism API (diagnostic; a collection issues many)", []string{"cluster_uuid", "uuid", "section"}, nil)
	// Collection error metric with detailed error message for CAPI
	descCollErrors = prometheus.NewDesc("nutanix_exporter_coll_errors", "Exporter: collection errors with detailed message", []string{"cluster_uuid", "uuid", "section", "error_msg", "collector"}, nil)
)

// healthDescs lists every descriptor the health collectors can emit.
var healthDescs = []*prometheus.Desc{
	descErrConnTimeout,
	descErrCollectionStillRunning,
	descErrException,
	descErrDNSFailure,
	descSuccessDeviceCmd,
	descTotalSuccessCmdExecDurationUS,
	descTotalSuccessCollectionDurationUS,
	descFailureDeviceCmd,
	descTotalFailureCmdExecDurationUS,
	descTotalFailureCollectionDurationUS,
	descTotalPollCycles,
	descSuccessfulPCCallNoErrors,
	descFailedCollections,
	descSuccessAPICalls,
	descFailedAPICalls,
	descCollErrors,
}

// emit writes this section's health metrics. The caller must hold h.mu for reading.
func (h *ExporterHealth) emit(ch chan<- prometheus.Metric, clusterUUID, uuid, section string) {
	counter := func(desc *prometheus.Desc, v uint64) {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.CounterValue, float64(v), clusterUUID, uuid, section)
	}

	counter(descErrConnTimeout, h.errConnTimeout)
	counter(descErrCollectionStillRunning, h.errCollectionStillRunning)
	counter(descErrException, h.errException)
	counter(descErrDNSFailure, h.errDNSFailure)
	counter(descSuccessDeviceCmd, h.successDeviceCmd)
	counter(descTotalSuccessCmdExecDurationUS, h.totalSuccessCmdExecDurationUS)
	counter(descTotalSuccessCollectionDurationUS, h.totalSuccessCollectionDurationUS)
	counter(descFailureDeviceCmd, h.failureDeviceCmd)
	counter(descTotalFailureCmdExecDurationUS, h.totalFailureCmdExecDurationUS)
	counter(descTotalFailureCollectionDurationUS, h.totalFailureCollectionDurationUS)
	counter(descTotalPollCycles, h.totalPollCycles)
	counter(descSuccessfulPCCallNoErrors, h.successfulPCCallNoErrors)
	counter(descFailedCollections, h.failedCollections)
	counter(descSuccessAPICalls, h.successAPICalls)
	counter(descFailedAPICalls, h.failedAPICalls)

	// Emit collection error metric with detailed error message if present
	if h.lastError != "" {
		ch <- prometheus.MustNewConstMetric(descCollErrors, prometheus.GaugeValue, 1, clusterUUID, uuid, section, h.lastError, "nutanix")
	}
}

// ExporterHealthCollector exposes ExporterHealth as Prometheus metrics
type ExporterHealthCollector struct{ section, uuid, clusterUUID string }

func NewExporterHealthCollector(section, uuid, clusterUUID string) *ExporterHealthCollector {
	return &ExporterHealthCollector{section: section, uuid: uuid, clusterUUID: clusterUUID}
}

func (c *ExporterHealthCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range healthDescs {
		ch <- d
	}
}

func (c *ExporterHealthCollector) Collect(ch chan<- prometheus.Metric) {
	h := getHealth(c.section)
	h.mu.RLock()
	defer h.mu.RUnlock()

	// All metrics include cluster_uuid, uuid, and section labels (in that order)
	h.emit(ch, c.clusterUUID, c.uuid, c.section)
}

// Helpers used by main and Nutanix client to record events

// MarkCollectionStart opens a collection for the section. It reports false when a
// collection is already running: that poll cycle is still counted, so it lowers the
// ratio of completed collections to poll cycles instead of being invisible.
func MarkCollectionStart(section string) bool {
	h := getHealth(section)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.collectionActive {
		h.errCollectionStillRunning++
		h.totalPollCycles++
		return false // Collection already active, don't start another
	}
	h.collectionActive = true
	h.collectionStartedAt = time.Now()
	h.inFlightIntervals = h.inFlightIntervals[:0]
	h.inFlightMergeAt = maxTrackedIntervals
	h.inFlightSuccessReq = 0
	h.inFlightFailureReq = 0
	return true // Collection started successfully
}

// MarkCollectionEnd closes the collection opened by MarkCollectionStart and books
// the whole poll cycle - counter, query duration and collection duration - into
// either the success or the failure bucket, so the two never disagree.
//
// A collection counts as failed when the caller reports failure, or when it issued
// requests and none of them succeeded (the device gave us nothing this cycle).
func MarkCollectionEnd(section string, success bool, duration time.Duration) {
	h := getHealth(section)
	h.mu.Lock()
	defer h.mu.Unlock()

	if !h.collectionActive {
		// No collection was open; nothing to book.
		return
	}

	if duration < 0 {
		duration = 0
	}
	wallClockUS := uint64(duration / time.Microsecond)

	// Time spent waiting on the device, clipped to the collection window so that it
	// can never exceed the collection itself.
	queryUS := unionDurationUS(h.inFlightIntervals, h.collectionStartedAt, h.collectionStartedAt.Add(duration))
	if queryUS > wallClockUS {
		queryUS = wallClockUS
	}

	totalRequests := h.inFlightSuccessReq + h.inFlightFailureReq
	failed := !success || (totalRequests > 0 && h.inFlightSuccessReq == 0)

	h.totalPollCycles++
	if failed {
		h.failureDeviceCmd++
		h.failedCollections++
		h.totalFailureCmdExecDurationUS += queryUS
		h.totalFailureCollectionDurationUS += wallClockUS
	} else {
		h.successDeviceCmd++
		h.totalSuccessCmdExecDurationUS += queryUS
		h.totalSuccessCollectionDurationUS += wallClockUS
		if h.inFlightFailureReq == 0 {
			h.successfulPCCallNoErrors++
		}
	}

	h.collectionActive = false
	h.inFlightIntervals = h.inFlightIntervals[:0]
	h.inFlightSuccessReq = 0
	h.inFlightFailureReq = 0
}

// MarkCmdSuccess records one successful HTTP request to Prism, given the wall-clock
// window it occupied, and books it against the section's open collection.
func MarkCmdSuccess(section string, start, end time.Time) {
	markCmd(section, start, end, true, true)
}

// MarkCmdFailure records one failed HTTP request to Prism. Its time is tracked
// exactly like a successful one, so no query time is ever left out of the
// collection it belongs to.
func MarkCmdFailure(section string, start, end time.Time) {
	markCmd(section, start, end, false, true)
}

// MarkCmdOutOfBand records an HTTP request that is not part of a device collection,
// such as the cluster UUID lookup behind a health scrape. It is counted in the
// per-call totals only: a collection that happens to be running for the same section
// belongs to a different scrape, and must not take on this request's query time, nor
// have its success or error accounting decided by it.
func MarkCmdOutOfBand(section string, start, end time.Time, success bool) {
	markCmd(section, start, end, success, false)
}

func markCmd(section string, start, end time.Time, success, inCollection bool) {
	h := getHealth(section)
	h.mu.Lock()
	defer h.mu.Unlock()

	if success {
		h.successAPICalls++
	} else {
		h.failedAPICalls++
	}

	if !inCollection || !h.collectionActive {
		return
	}

	if success {
		h.inFlightSuccessReq++
	} else {
		h.inFlightFailureReq++
	}
	h.trackRequestLocked(start, end)
}

// trackRequestLocked remembers a request window for the open collection. The caller
// must hold h.mu.
func (h *ExporterHealth) trackRequestLocked(start, end time.Time) {
	if end.Before(start) {
		end = start
	}
	h.inFlightIntervals = append(h.inFlightIntervals, requestInterval{start: start, end: end})
	if len(h.inFlightIntervals) >= h.inFlightMergeAt {
		h.inFlightIntervals = mergeIntervals(h.inFlightIntervals)
		h.inFlightMergeAt = 2*len(h.inFlightIntervals) + maxTrackedIntervals
	}
}

// mergeIntervals collapses overlapping windows, keeping the union they cover.
func mergeIntervals(iv []requestInterval) []requestInterval {
	if len(iv) < 2 {
		return iv
	}
	sort.Slice(iv, func(i, j int) bool { return iv[i].start.Before(iv[j].start) })
	merged := iv[:1]
	for _, r := range iv[1:] {
		last := &merged[len(merged)-1]
		if r.start.After(last.end) {
			merged = append(merged, r)
			continue
		}
		if r.end.After(last.end) {
			last.end = r.end
		}
	}
	return merged
}

// unionDurationUS returns how much of [lo, hi] is covered by at least one request
// window, in microseconds. Parallel requests are counted once.
func unionDurationUS(iv []requestInterval, lo, hi time.Time) uint64 {
	if len(iv) == 0 || !hi.After(lo) {
		return 0
	}

	clipped := make([]requestInterval, 0, len(iv))
	for _, r := range iv {
		start, end := r.start, r.end
		if start.Before(lo) {
			start = lo
		}
		if end.After(hi) {
			end = hi
		}
		if end.After(start) {
			clipped = append(clipped, requestInterval{start: start, end: end})
		}
	}
	if len(clipped) == 0 {
		return 0
	}

	var total time.Duration
	for _, r := range mergeIntervals(clipped) {
		total += r.end.Sub(r.start)
	}
	return uint64(total / time.Microsecond)
}

func IncConnTimeout(section string) {
	h := getHealth(section)
	h.mu.Lock()
	h.errConnTimeout++
	h.mu.Unlock()
}
func IncDNSFailure(section string) {
	h := getHealth(section)
	h.mu.Lock()
	h.errDNSFailure++
	h.mu.Unlock()
}
func IncException(section string) {
	h := getHealth(section)
	h.mu.Lock()
	h.errException++
	h.mu.Unlock()
}

// SetLastError stores a detailed error message for the section
// This will be emitted as a metric label for CAPI to consume
func SetLastError(section string, errMsg string) {
	h := getHealth(section)
	h.mu.Lock()
	h.lastError = errMsg
	h.mu.Unlock()
}

// GetLastError retrieves the last error message for the section
func GetLastError(section string) string {
	h := getHealth(section)
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.lastError
}

// ClearLastError clears the last error message for the section
func ClearLastError(section string) {
	h := getHealth(section)
	h.mu.Lock()
	h.lastError = ""
	h.mu.Unlock()
}

// SetClusterUUID stores the actual Nutanix cluster UUID for the section
// This should be called after successfully retrieving the cluster UUID from the API
func SetClusterUUID(section string, clusterUUID string) {
	h := getHealth(section)
	h.mu.Lock()
	h.clusterUUID = clusterUUID
	h.mu.Unlock()
}

// GetStoredClusterUUID retrieves the stored cluster UUID for the section
// Returns empty string if not set
func GetStoredClusterUUID(section string) string {
	h := getHealth(section)
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.clusterUUID
}

// AllSectionsHealthCollector collects health metrics for ALL configured sections
// This is used when health=true is called without a specific section parameter
type AllSectionsHealthCollector struct{}

func NewAllSectionsHealthCollector() *AllSectionsHealthCollector {
	return &AllSectionsHealthCollector{}
}

func (c *AllSectionsHealthCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range healthDescs {
		ch <- d
	}
}

func (c *AllSectionsHealthCollector) Collect(ch chan<- prometheus.Metric) {
	healthMu.RLock()
	// Copy sections to avoid holding lock during metric emission
	sections := make([]string, 0, len(healthBySection))
	for section := range healthBySection {
		sections = append(sections, section)
	}
	healthMu.RUnlock()

	// Emit health metrics for each section
	for _, section := range sections {
		h := getHealth(section)
		h.mu.RLock()

		// Use stored cluster UUID if available, otherwise an empty cluster_uuid label
		// indicates an unknown cluster
		clusterUUID := h.clusterUUID
		uuid := clusterUUID // Use same value for uuid label
		h.emit(ch, clusterUUID, uuid, section)

		h.mu.RUnlock()
	}
}
