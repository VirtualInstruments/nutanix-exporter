package nutanix

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCapiCollectionHealthFormulasEndToEnd drives the real HTTP client against a
// Prism stub that answers some endpoints with 404, the way the v1/v2 simulator
// does, and checks the three CAPI collection health metrics that regressed:
//
//	Avg Response Processing Duration        >= 0
//	Avg Failed Response Processing Duration >= 0
//	% Collections Completed on Time         in [0, 1]
func TestCapiCollectionHealthFormulasEndToEnd(t *testing.T) {
	resetHealth()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// endpoints the simulator does not implement
		if strings.Contains(r.URL.Path, "virtual_nics") {
			time.Sleep(2 * time.Millisecond)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		time.Sleep(3 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"entities": []}`))
	}))
	defer server.Close()

	const (
		pollCycles          = 3
		requestsPerCycle    = 20
		parallelRequests    = 10
		processingPerCycle  = 5 * time.Millisecond
		expectedAPIRequests = pollCycles * requestsPerCycle
	)

	api := NewNutanix(server.URL, "user", "pass", parallelRequests)
	section := server.URL // nutanix.go keys health state on the client URL

	for cycle := 0; cycle < pollCycles; cycle++ {
		collStart := time.Now()
		require.True(t, MarkCollectionStart(section))

		var wg sync.WaitGroup
		semaphore := make(chan struct{}, parallelRequests)
		for i := 0; i < requestsPerCycle; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				semaphore <- struct{}{}
				defer func() { <-semaphore }()

				var resp *http.Response
				if i%2 == 0 {
					resp, _ = api.makeV1Request("GET", fmt.Sprintf("/vms/vm-%d/virtual_nics", i), nil)
				} else {
					resp, _ = api.makeV2Request("GET", "/hosts", nil)
				}
				if resp != nil {
					resp.Body.Close()
				}
			}(i)
		}
		wg.Wait()

		// response parsing, metric formatting, ...
		time.Sleep(processingPerCycle)
		MarkCollectionEnd(section, true, time.Since(collStart))
	}

	s := scrapeSection(t, section)
	avgOverhead, avgFailureOverhead, pctOnTime := capiOverheads(s)

	t.Logf("AverageDeviceOverheadDuration_US=%.0f AverageFailureOverheadDuration_US=%.0f PercentCollectionsCompletedOnTime=%.3f",
		avgOverhead, avgFailureOverhead, pctOnTime)

	assert.Equal(t, float64(expectedAPIRequests/2), s["nutanix_exporter_SuccessAPICalls_C"])
	assert.Equal(t, float64(expectedAPIRequests/2), s["nutanix_exporter_FailedAPICalls_C"])
	assert.Equal(t, float64(pollCycles), s["nutanix_exporter_SuccessDeviceCommand_C"])
	assert.Equal(t, float64(pollCycles), s["nutanix_exporter_TotalPollCycles_C"])
	assert.Equal(t, float64(0), s["nutanix_exporter_FailureDeviceCommand_C"])

	assert.GreaterOrEqual(t, avgOverhead, float64(0), "avg response processing duration must not be negative")
	assert.GreaterOrEqual(t, avgFailureOverhead, float64(0), "avg failed response processing duration must not be negative")
	assert.LessOrEqual(t, pctOnTime, float64(1), "percent collections completed on time must not exceed 1")
	assert.Greater(t, pctOnTime, float64(0))

	// The processing sleep has to show up as overhead rather than being swallowed
	assert.Greater(t, avgOverhead, float64(processingPerCycle/time.Microsecond)*0.5)
	// and the collection must still cover the time spent waiting on the device
	assert.Greater(t, s["nutanix_exporter_TotalSuccessDeviceCmdExecDuration_US"], float64(0))
	assert.GreaterOrEqual(t, s["nutanix_exporter_TotalSuccessDeviceCollectionDuration_US"],
		s["nutanix_exporter_TotalSuccessDeviceCmdExecDuration_US"])
}
