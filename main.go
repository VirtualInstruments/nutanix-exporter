//
// nutanix-exporter
//
// Prometheus Exportewr for Nutanix API
//
// Version: v0.5.1
// Author: Martin Weber <martin.weber@de.clara.net>
// Company: Claranet GmbH
//

package main

import (
	"flag"
	"fmt"
	"net/http"
	"nutanix-exporter/internal/nutanix"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	log "github.com/sirupsen/logrus"
	yaml "gopkg.in/yaml.v2"
)

var (
	namespace       = "nutanix"
	nutanixURL      = flag.String("nutanix.url", "", "Nutanix URL to connect to API https://nutanix.local.host:9440")
	nutanixUser     = flag.String("nutanix.username", "<no value>", "Nutanix API User")
	nutanixPassword = flag.String("nutanix.password", "<no value>", "Nutanix API User Password")
	listenAddress   = flag.String("listen-address", ":9405", "The address to lisiten on for HTTP requests.")
	nutanixConfig   = flag.String("nutanix.conf", "", "Which Nutanixconf.yml file should be used")

	configModTime        time.Time    = time.Time{}
	configFileWasMissing              = false
	clusterUUIDCache                  = make(map[string]string) // Cache cluster UUID per section
	clusterUUIDCacheMu   sync.RWMutex                           // Mutex for thread-safe cache access
)

type cluster struct {
	Host                string          `yaml:"nutanix_host"`
	Username            string          `yaml:"nutanix_user"`
	Password            string          `yaml:"nutanix_password"`
	LogLevel            string          `yaml:"log_level"`
	MaxParallelRequests int             `yaml:"max_parallel_requests"`
	Collect             map[string]bool `yaml:"collect"`
}

// type clusterCollect struct {
// 	Vms               string `yaml:"vms"`
// 	Cluster           string `yaml:"cluster"`
// 	StorageContainers string `yaml:"storage_containers"`
// 	Hosts             string `yaml:"hosts"`
// }

func main() {
	// add config file watch
	go monitorConfigFileChange()

	flag.Parse()

	//Use locale configfile
	var config map[string]cluster
	var file []byte = nil
	var err error

	if len(*nutanixConfig) > 0 {
		//Read complete Config
		file, err = os.ReadFile(*nutanixConfig)
		if err != nil {
			log.Infof("No config file by name %s found. Using dummy config...", *nutanixConfig)
			file = nil // use default config
			configFileWasMissing = true
		}
	}
	if file == nil {
		file = []byte(fmt.Sprintf("default:\n  nutanix_host: %s\n  nutanix_user: %s\n  nutanix_password: %s}",
			*nutanixURL, *nutanixUser, *nutanixPassword))
	}

	log.Debugf("Config File readed")
	err = yaml.Unmarshal(file, &config)
	if err != nil {
		log.Fatal(err)
	}
	log.Debug("Config file unmarshalled")

	//	http.Handle("/metrics", prometheus.Handler())
	http.HandleFunc("/metrics", metricsHandler(config))

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`<html>
		<head><title>Nutanix Exporter</title></head>
		<body>
		<h1>Nutanix Exporter</h1>
		<p><a href="/metrics">Metrics</a></p>
		</body>
		</html>`))
	})

	log.Infof("Starting Server: %s", *listenAddress)
	err = http.ListenAndServe(*listenAddress, nil)
	if err != nil {
		log.Fatal(err)
	}
}

// safeCollector keeps a panicking collector from taking the exporter down with it.
// The Prometheus registry runs Describe and Collect in goroutines of its own
// (registry.Register and registry.Gather), so a panic raised in either reaches the
// top of a goroutine the HTTP handler never sees: no recover in the handler can
// catch it and the whole process dies, losing every health counter it had. The only
// place a recover works is inside the collector, which is what this wrapper adds.
// A collector that panicked has not collected, so the wrapper also reports the cycle
// failed and hands the registry an error, which turns the scrape into a 500. Serving
// 200 with whatever was gathered before the panic would be worse than failing: the
// translator would read a short entity list as entities having disappeared.
type safeCollector struct {
	prometheus.Collector
	name      string
	onFailure func()

	mu  sync.Mutex
	err error
}

func (c *safeCollector) Describe(ch chan<- *prometheus.Desc) {
	// recover() only reports a panic when the deferred function calls it itself, so
	// the recovered value is passed on rather than recovered a frame deeper.
	defer func() { c.handlePanic("Describe", recover()) }()
	c.Collector.Describe(ch)
}

func (c *safeCollector) Collect(ch chan<- prometheus.Metric) {
	// A collector whose Describe panicked is registered as an unchecked collector, so
	// Collect still runs and is where the error reaches the registry either way.
	defer func() {
		c.handlePanic("Collect", recover())
		if err := c.failure(); err != nil {
			ch <- prometheus.NewInvalidMetric(prometheus.NewInvalidDesc(err), err)
		}
	}()
	c.Collector.Collect(ch)
}

func (c *safeCollector) handlePanic(phase string, p interface{}) {
	if p == nil {
		return
	}

	log.Errorf("Panic in %s of the %s collector: %v", phase, c.name, p)
	c.mu.Lock()
	if c.err == nil {
		c.err = fmt.Errorf("%s collector panicked in %s: %v", c.name, phase, p)
	}
	c.mu.Unlock()
	c.onFailure()
}

func (c *safeCollector) failure() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// statusRecorder remembers the status code written to a response so the handler can
// tell a scrape it actually served from one that failed. promhttp answers a failed
// gather with a 500 and no panic, which otherwise looked exactly like a success.
type statusRecorder struct {
	http.ResponseWriter
	status   int
	writeErr error
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	n, err := s.ResponseWriter.Write(b)
	if err != nil && s.writeErr == nil {
		// promhttp can return normally after a failed write - a client that hung up
		// mid-body, say - leaving a 200 status on a response that delivered nothing.
		s.writeErr = err
	}
	return n, err
}

// ok reports whether the metrics actually reached the client: the response has to
// carry a non-error status and to have been written without error. A handler that
// wrote nothing leaves status at zero, which net/http turns into 200.
func (s *statusRecorder) ok() bool {
	return s.writeErr == nil && (s.status == 0 || (s.status >= 200 && s.status < 400))
}

// metricsHandler serves /metrics for the given configuration. It is built here rather
// than written inline in main so that tests can drive the real handler, including the
// collection accounting around a scrape and the 503 an overlapping scrape receives.
func metricsHandler(config map[string]cluster) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		params := r.URL.Query()
		sectionParam := params.Get("section")
		healthOnly := strings.EqualFold(params.Get("health"), "true")

		registry := prometheus.NewRegistry()

		// If section is not provided, default to "default" section
		if len(sectionParam) == 0 {
			// If health=true with no section, collect health metrics for all sections only
			if healthOnly {
				log.Infof("health=true with no section specified, collecting health metrics for all configured sections")

				// Use AllSectionsHealthCollector to collect health metrics for ALL sections in one call
				registry.MustRegister(nutanix.NewAllSectionsHealthCollector())

				// For all-sections health mode, only return health metrics (not regular metrics)
				h := promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
				h.ServeHTTP(w, r)
				return
			}

			// No section and no health=true: default to "default" section (original behavior)
			// This preserves backward compatibility - returns only regular metrics for default section
			sectionParam = "default"
		}

		// Single section mode - original behavior
		section := sectionParam

		log.Infof("Section: %s", section)
		log.Debug("Create Nutanix instance")

		var collecthostnics bool = false
		var collectvmnics bool = false
		var maxParallelReq int = 0
		// Section is always provided as host IP (e.g., "10.20.10.40") and should match config key
		conf, ok := config[section]

		// The connection details stay in locals belonging to this request. They used to
		// be written into the process-global nutanix.url/username/password flags and read
		// back further down, so two scrapes of different sections running at once could
		// send one section's credentials to the other section's host, and book the
		// resulting traffic under the wrong section's health counters.
		var host, username, password string
		var healthSectionKey string // Key used for health tracking - must match what nutanix.go uses

		if ok {
			switch strings.ToLower(conf.LogLevel) {
			case "debug":
				log.SetLevel(log.DebugLevel)
			case "trace":
				log.SetLevel(log.TraceLevel)
			default:
				log.SetLevel(log.InfoLevel)
			}
			host = conf.Host
			username = conf.Username
			password = conf.Password
			// Use host URL as-is for health section key (must match what nutanix.go uses in g.url)
			// nutanix.go uses g.url directly (e.g., "https://10.20.10.40:9440") for health tracking
			// Since section = host IP and conf.Host = full URL, this ensures health tracking matches API calls
			healthSectionKey = conf.Host
			maxParallelReq = conf.MaxParallelRequests
			if hostnicsValue, exists := conf.Collect["hostnics"]; exists {
				collecthostnics = hostnicsValue
			}
			if vmnicsValue, exists := conf.Collect["vmnics"]; exists {
				collectvmnics = vmnicsValue
			}
		} else {
			// Section not found
			healthSectionKey = section
			if !healthOnly {
				log.Warnf("Section '%s' not found in config file", section)
			}
		}

		// Get cluster UUID for health metrics - this is needed for health tracking and should be done before any API calls
		healthUUID := ""  //
		clusterUUID := "" //

		if healthOnly {
			// A health scrape only reads the counters back out. It collects no device
			// data, so it is not a poll cycle and must not be booked as a collection -
			// doing so diluted the collection durations and inflated TotalPollCycles_C.
			// For health-only requests, try to get cluster UUID
			if ok {
				// Check cache first (thread-safe)
				clusterUUIDCacheMu.RLock()
				cachedUUID, found := clusterUUIDCache[section]
				clusterUUIDCacheMu.RUnlock()

				if found {
					healthUUID = cachedUUID
					clusterUUID = cachedUUID
					log.Debugf("Using cached cluster UUID for section %s: %s", section, healthUUID)
					// Also store in health tracking for AllSectionsHealthCollector
					nutanix.SetClusterUUID(healthSectionKey, cachedUUID)
				} else if len(host) > 0 {
					// Create Nutanix API client and try to get cluster UUID
					log.Infof("Host: %s", host)
					tempAPI := nutanix.NewNutanix(host, username, password, maxParallelReq)
					// This lookup belongs to the health scrape, not to any device
					// collection: keep it out of the accounting of a data collection
					// that may be running for the same section right now, and out of
					// that section's error counters and last-error string.
					tempAPI.SetCollectionAccounting(false)
					clusterUUIDValue, err := tempAPI.GetClusterUUID()
					if err != nil {
						log.Debugf("Failed to get cluster UUID for health metrics: %v", err)
						healthUUID = ""
						clusterUUID = ""
					} else {
						healthUUID = clusterUUIDValue
						clusterUUID = clusterUUIDValue
						// Cache it for future requests (thread-safe)
						clusterUUIDCacheMu.Lock()
						clusterUUIDCache[section] = clusterUUIDValue
						clusterUUIDCacheMu.Unlock()
						log.Infof("Successfully fetched and cached cluster UUID for section %s: %s", section, healthUUID)
						// Also store in health tracking for AllSectionsHealthCollector
						nutanix.SetClusterUUID(healthSectionKey, clusterUUIDValue)
					}
				}
			} else {
				// Config section not found - use defaults (empty UUIDs) for health metrics to indicate unknown cluster
				healthUUID = ""
				clusterUUID = ""
			}

			// Register health collector only when health=true is explicitly requested
			registry.MustRegister(nutanix.NewExporterHealthCollector(healthSectionKey, healthUUID, clusterUUID))
			h := promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
			h.ServeHTTP(w, r)
			return
		}

		// Regular metrics collection (healthOnly is false): this is the device
		// collection for this poll cycle, so health accounting wraps it.
		// Health metrics are tracked but not exposed - only register regular collectors
		collStart := time.Now()
		if !nutanix.MarkCollectionStart(healthSectionKey) {
			// The previous collection for this section is still running.
			// MarkCollectionStart has already recorded the poll cycle it could not
			// serve; answer with an error rather than an empty 200 body.
			log.Warnf("Collection already in progress for section '%s', skipping this scrape", section)
			http.Error(w, fmt.Sprintf("Collection already in progress for section '%s'", section), http.StatusServiceUnavailable)
			return
		}

		// A cycle counts as a success only once a scrape has been served, without a
		// panic and without an error status. Starting from true booked a panic raised
		// while registering a collector, or promhttp's 500 on a failed gather, as a
		// clean collection.
		collectionSuccess := false
		defer func() {
			nutanix.MarkCollectionEnd(healthSectionKey, collectionSuccess, time.Since(collStart))
		}()

		// Ensure Nutanix API client is created
		if !ok || host == "" {
			// Section not found or missing config
			log.Errorf("Cannot create Nutanix API client: missing configuration for section '%s'", section)
			http.Error(w, fmt.Sprintf("Section '%s' not found in config", section), http.StatusNotFound)
			return
		}
		nutanixAPI := nutanix.NewNutanix(host, username, password, maxParallelReq)

		// Fetch and store cluster UUID for health metrics during regular collection
		// This ensures AllSectionsHealthCollector has the correct UUID even without health=true requests
		clusterUUIDCacheMu.RLock()
		cachedUUID, found := clusterUUIDCache[section]
		clusterUUIDCacheMu.RUnlock()

		if found {
			// Use cached UUID and ensure it's stored in health tracking
			nutanix.SetClusterUUID(healthSectionKey, cachedUUID)
		} else {
			// Try to fetch cluster UUID
			clusterUUIDValue, err := nutanixAPI.GetClusterUUID()
			if err != nil {
				log.Debugf("Failed to get cluster UUID during regular collection: %v", err)
			} else {
				// Cache it and store in health tracking
				clusterUUIDCacheMu.Lock()
				clusterUUIDCache[section] = clusterUUIDValue
				clusterUUIDCacheMu.Unlock()
				nutanix.SetClusterUUID(healthSectionKey, clusterUUIDValue)
				log.Debugf("Fetched and cached cluster UUID during regular collection: %s", clusterUUIDValue)
			}
		}

		// Poll cycles are tracked automatically when MarkCollectionEnd is called
		// No ticker needed - each scrape from Prometheus receiver = one poll cycle
		rec := &statusRecorder{ResponseWriter: w}
		served := false

		// Set from the registry's own goroutines when a collector panics, so it has
		// to be safe for concurrent use.
		var collectorFailed atomic.Bool

		checkCollect := func(c map[string]bool, f string) bool {
			val, exist := c[f]
			return !exist || (exist && val)
		}
		register := func(name string, c prometheus.Collector) {
			log.Debugf("Register %s", name)
			registry.MustRegister(&safeCollector{
				Collector: c,
				name:      name,
				onFailure: func() { collectorFailed.Store(true) },
			})
		}

		// This recover covers the handler's own goroutine - promhttp, and MustRegister
		// itself. Panics inside a collector are caught by safeCollector instead,
		// because the registry runs collectors elsewhere.
		func() {
			defer func() {
				if p := recover(); p != nil {
					log.Errorf("Panic while collecting metrics for section '%s': %v", section, p)
				}
			}()

			if checkCollect(conf.Collect, "storage_containers") {
				register("StorageContainersCollector", nutanix.NewStorageContainersCollector(nutanixAPI))
			}
			if checkCollect(conf.Collect, "hosts") {
				register("HostsCollector", nutanix.NewHostsCollector(nutanixAPI, collecthostnics))
			}
			if checkCollect(conf.Collect, "cluster") {
				register("ClusterCollector", nutanix.NewClusterCollector(nutanixAPI))
			}
			if checkCollect(conf.Collect, "vms") {
				register("VmsCollector", nutanix.NewVmsCollector(nutanixAPI, collectvmnics))
			}
			if checkCollect(conf.Collect, "snapshots") {
				register("SnapshotsCollector", nutanix.NewSnapshotsCollector(nutanixAPI))
			}
			if checkCollect(conf.Collect, "virtual_disks") {
				register("VirtualDisksCollector", nutanix.NewVirtualDisksCollector(nutanixAPI))
			}

			h := promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
			h.ServeHTTP(rec, r)
			served = true
		}()

		// A scrape cut short by a panic in the handler has written nothing, and
		// net/http would otherwise answer it with an empty 200.
		if !served && rec.status == 0 {
			http.Error(rec, fmt.Sprintf("Metrics collection failed for section '%s'", section), http.StatusInternalServerError)
		}

		collectionSuccess = served && rec.ok() && !collectorFailed.Load()
	}
}

func monitorConfigFileChange() {
	for {
		select {
		case <-time.After(time.Minute):
			fileInfo, err := os.Stat(*nutanixConfig)
			if err != nil {
				log.Errorf("Failed to get config file (%v) err : %v\n", *nutanixConfig, err.Error())
				configFileWasMissing = true
			} else {
				modTime := fileInfo.ModTime()
				if configFileWasMissing || (!configModTime.IsZero() && configModTime != modTime) {
					log.Infof("Config %v file has changed. Restarting exporter...\n", *nutanixConfig)
					os.Exit(1)
				}
				configModTime = modTime
			}
		}
	}
}
