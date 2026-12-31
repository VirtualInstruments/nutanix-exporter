//
// nutanix-exporter
//
// Prometheus Exportewr for Nutanix API
//
// Author: Martin Weber <martin.weber@de.clara.net>
// Company: Claranet GmbH
//

package nutanix

import (
	//	"os"
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	PRISM_API_PATH_VERSION_V1     = "v1/"
	PRISM_API_PATH_VERSION_V2     = "v2.0/"
	HTTP_TIMEOUT                  = 10 * time.Second
	MAX_PARALLEL_REQUESTS_DEFAULT = 10
)

type RequestParams struct {
	body   string
	params url.Values
}

type Nutanix struct {
	url                 string
	username            string
	password            string
	maxParallelRequests int
	httpClient          *http.Client
	httpClientOnce      sync.Once

	// collectionAccounting says whether this client's requests belong to the device
	// collection of their section. It is false for clients that only serve a health
	// scrape, so their requests never join a collection started by another scrape.
	collectionAccounting bool
}

// SetCollectionAccounting controls whether this client's requests are booked against
// the section's open device collection. Turn it off for requests made outside a
// collection, such as the cluster UUID lookup behind a health-only scrape.
func (g *Nutanix) SetCollectionAccounting(enabled bool) {
	g.collectionAccounting = enabled
}

// The Error*_C counters and the last-error string describe device collections, so a
// request made outside one - the cluster UUID lookup behind a health scrape - has to
// leave them alone. Otherwise such a lookup could clear a collection's real error
// just before the health scrape reports it, or raise an error counter for a
// collection that never failed.
func (g *Nutanix) incConnTimeout() {
	if g.collectionAccounting {
		IncConnTimeout(g.url)
	}
}

func (g *Nutanix) incDNSFailure() {
	if g.collectionAccounting {
		IncDNSFailure(g.url)
	}
}

func (g *Nutanix) incException() {
	if g.collectionAccounting {
		IncException(g.url)
	}
}

func (g *Nutanix) setLastError(format string, args ...interface{}) {
	if g.collectionAccounting {
		SetLastError(g.url, fmt.Sprintf(format, args...))
	}
}

func (g *Nutanix) clearLastError() {
	if g.collectionAccounting {
		ClearLastError(g.url)
	}
}

// markCmd records the outcome of one request against the section's health state.
func (g *Nutanix) markCmd(start time.Time, success bool) {
	end := time.Now()
	switch {
	case !g.collectionAccounting:
		MarkCmdOutOfBand(g.url, start, end, success)
	case success:
		MarkCmdSuccess(g.url, start, end)
	default:
		MarkCmdFailure(g.url, start, end)
	}
}

// isTimeoutError reports whether err is a timeout, whichever stage of the request it
// came from. net/http reports a client timeout as a net.Error whose Timeout is true,
// including the one that cuts short a body transfer, where the text match alone is
// not enough: that error reads "context deadline exceeded ... while reading body".
func isTimeoutError(err error) bool {
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "timeout")
}

func (g *Nutanix) makeV1Request(reqType string, action string, params url.Values) (*http.Response, error) {
	return g.makeRequestWithParams(PRISM_API_PATH_VERSION_V1, reqType, action, RequestParams{params: params})
}

func (g *Nutanix) makeV2Request(reqType string, action string, params url.Values) (*http.Response, error) {
	return g.makeRequestWithParams(PRISM_API_PATH_VERSION_V2, reqType, action, RequestParams{params: params})
}

// getHTTPClient returns a shared HTTP client with connection pooling
func (g *Nutanix) getHTTPClient() *http.Client {
	g.httpClientOnce.Do(func() {
		tr := &http.Transport{
			TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
			MaxIdleConns:        100,              // Maximum idle connections across all hosts
			MaxIdleConnsPerHost: 10,               // Maximum idle connections per host
			IdleConnTimeout:     90 * time.Second, // Close idle connections after 90s
			DisableKeepAlives:   false,            // Enable HTTP keep-alive
		}
		g.httpClient = &http.Client{
			Transport: tr,
			Timeout:   HTTP_TIMEOUT,
		}
	})
	return g.httpClient
}

func (g *Nutanix) makeRequestWithParams(versionPath, reqType, action string, p RequestParams) (*http.Response, error) {
	_url := strings.Trim(g.url, "/")
	_url += "/PrismGateway/services/rest/" + versionPath
	_url += strings.Trim(action, "/") + "/"

	log.Debugf("URL: %s", _url)

	// Use shared HTTP client with connection pooling
	netClient := g.getHTTPClient()

	body := p.body

	if len(p.params) > 0 {
		_url += "?" + p.params.Encode()
	}

	// The clock starts before the request is built: building it can fail, and that
	// attempt belongs to this collection too.
	start := time.Now()

	req, err := http.NewRequest(reqType, _url, strings.NewReader(body))
	if err != nil {
		log.Errorf("failed to create request; error=%v\n", err)
		// Nothing left the process, but recording nothing at all let a collection
		// whose every request failed this way - a malformed host, say - be booked as
		// a clean success, because it looked like a collection that made no requests.
		g.incException()
		g.setLastError("Failed to build request for '%s': %s", g.url, err.Error())
		g.markCmd(start, false)
		return nil, err
	}
	//req.Header.Set("Content-Type", "text/JSON")

	req.SetBasicAuth(g.username, g.password)

	resp, err := netClient.Do(req)
	if err != nil {
		log.Errorf("failed to execute request; error=%v\n", err)
		// heuristics for health and detailed error messages
		if isTimeoutError(err) {
			g.incConnTimeout()
			g.setLastError("Connection timeout - device '%s' not responding. Check network connectivity and ensure the Prism Central is accessible.", g.url)
		} else if strings.Contains(strings.ToLower(err.Error()), "no such host") {
			g.incDNSFailure()
			g.setLastError("DNS lookup failed - unable to resolve hostname for '%s'. Verify the endpoint URL is correct.", g.url)
		} else if strings.Contains(strings.ToLower(err.Error()), "connection refused") {
			g.incException()
			g.setLastError("Connection refused by '%s'. Verify the Prism Central service is running and the port is correct.", g.url)
		} else if strings.Contains(strings.ToLower(err.Error()), "certificate") || strings.Contains(strings.ToLower(err.Error()), "tls") {
			g.incException()
			g.setLastError("TLS/Certificate error connecting to '%s'. Check certificate configuration.", g.url)
		} else {
			g.incException()
			g.setLastError("Failed to connect to '%s': %s", g.url, err.Error())
		}
		g.markCmd(start, false)
		return nil, err
	}

	if resp.StatusCode >= 400 {
		resp.Body.Close()
		log.Errorf("error status from server; status=%v code=%v\n", resp.Status, resp.StatusCode)
		// Set detailed error message based on HTTP status code
		switch resp.StatusCode {
		case 401:
			g.setLastError("Authentication failed (HTTP 401) - invalid username or password for endpoint '%s'.", g.url)
		case 403:
			g.setLastError("Access forbidden (HTTP 403) - insufficient permissions for endpoint '%s'. Check user role and permissions.", g.url)
		case 404:
			g.setLastError("Resource not found (HTTP 404) - API endpoint not available at '%s'. Verify API version compatibility.", g.url)
		case 429:
			g.setLastError("Rate limited (HTTP 429) by endpoint '%s'. Too many requests - will retry.", g.url)
		case 500, 502, 503, 504:
			g.setLastError("Server error (HTTP %d) from '%s'. The Prism Central may be overloaded or experiencing issues.", resp.StatusCode, g.url)
		default:
			g.setLastError("HTTP error %d from '%s': %s", resp.StatusCode, g.url, resp.Status)
		}
		g.markCmd(start, false)
		return nil, fmt.Errorf("error status received")
	}

	// Do returns as soon as the response headers arrive, so the body transfer is
	// still ahead of us. Read it here, while the clock is running. Left to the
	// caller's decode it fell outside DeviceCmdExecDuration and was charged instead
	// to the exporter's own processing time, which inflated the response-processing
	// durations derived from it - most visibly on large /vms pages. Buffering also
	// returns the connection to the pool whether or not the caller closes the body.
	payload, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil {
		log.Errorf("failed to read response body; error=%v\n", readErr)
		// Do returns as soon as the headers are in, so a device that sends headers
		// within HTTP_TIMEOUT and then stalls mid-body fails here rather than above.
		// That is the same connection timeout and is counted as one: booked as a
		// generic exception instead, a stalled transfer left
		// ErrorPCNoDataConnectionTimeout_C at zero and hid the real failure mode.
		if isTimeoutError(readErr) {
			g.incConnTimeout()
			g.setLastError("Connection timeout - device '%s' stopped responding while sending the response body. Check network connectivity and ensure the Prism Central is accessible.", g.url)
		} else {
			g.incException()
			g.setLastError("Failed to read response from '%s': %s", g.url, readErr.Error())
		}
		g.markCmd(start, false)
		return nil, readErr
	}
	resp.Body = io.NopCloser(bytes.NewReader(payload))

	// Clear any previous error on success
	g.clearLastError()
	g.markCmd(start, true)
	return resp, nil
}

// decodeV1Request and decodeV2Request perform one request and decode its body, then
// release it. Pagination loops call these per page: the body a request returns is
// buffered (see makeRequestWithParams), so holding every page's response until the
// whole inventory has been fetched would keep each raw page in memory alongside the
// decoded entities. Scoping the close to one page lets a finished page be reclaimed
// before the next one is fetched.
func (g *Nutanix) decodeV1Request(action string, params url.Values, v interface{}) error {
	return decodeResponse(g.makeV1Request("GET", action, params))(v)
}

func (g *Nutanix) decodeV2Request(action string, params url.Values, v interface{}) error {
	return decodeResponse(g.makeV2Request("GET", action, params))(v)
}

func decodeResponse(resp *http.Response, err error) func(v interface{}) error {
	return func(v interface{}) error {
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		return json.NewDecoder(resp.Body).Decode(v)
	}
}

func NewNutanix(url, username, password string, maxParallelReq int) *Nutanix {
	nu := Nutanix{
		url:                  url,
		username:             username,
		password:             password,
		maxParallelRequests:  maxParallelReq,
		collectionAccounting: true,
	}
	if nu.maxParallelRequests <= 0 {
		nu.maxParallelRequests = MAX_PARALLEL_REQUESTS_DEFAULT
	}
	log.Debugf("Max parallel request count is set to %d", nu.maxParallelRequests)
	return &nu
}

// GetClusterUUID retrieves the cluster UUID from the Nutanix API
func (g *Nutanix) GetClusterUUID() (string, error) {
	resp, err := g.makeV2Request("GET", "/cluster/", nil)
	if err != nil {
		return "", fmt.Errorf("failed to get cluster info: %w", err)
	}
	defer resp.Body.Close()

	var clusterInfo map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&clusterInfo); err != nil {
		return "", fmt.Errorf("failed to decode cluster info: %w", err)
	}

	uuid, ok := clusterInfo["uuid"].(string)
	if !ok {
		return "", fmt.Errorf("cluster UUID not found in response")
	}

	return uuid, nil
}
