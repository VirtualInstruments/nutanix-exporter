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
	http.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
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
			*nutanixURL = conf.Host
			// Use host URL as-is for health section key (must match what nutanix.go uses in g.url)
			// nutanix.go uses g.url directly (e.g., "https://10.20.10.40:9440") for health tracking
			// Since section = host IP and conf.Host = full URL, this ensures health tracking matches API calls
			healthSectionKey = conf.Host
			*nutanixUser = conf.Username
			*nutanixPassword = conf.Password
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
		var nutanixAPI *nutanix.Nutanix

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
				} else if len(conf.Host) > 0 {
					// Create Nutanix API client and try to get cluster UUID
					log.Infof("Host: %s", *nutanixURL)
					tempAPI := nutanix.NewNutanix(*nutanixURL, *nutanixUser, *nutanixPassword, maxParallelReq)
					// This lookup belongs to the health scrape, not to any device
					// collection: keep it out of the accounting of a data collection
					// that may be running for the same section right now.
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

		// Track collection success - starts as true, set to false on errors
		collectionSuccess := true
		defer func() {
			nutanix.MarkCollectionEnd(healthSectionKey, collectionSuccess, time.Since(collStart))
		}()

		// Ensure Nutanix API client is created
		if nutanixAPI == nil {
			if !ok || *nutanixURL == "" {
				// Section not found or missing config
				log.Errorf("Cannot create Nutanix API client: missing configuration for section '%s'", section)
				collectionSuccess = false
				http.Error(w, fmt.Sprintf("Section '%s' not found in config", section), http.StatusNotFound)
				return
			}
			nutanixAPI = nutanix.NewNutanix(*nutanixURL, *nutanixUser, *nutanixPassword, maxParallelReq)
		}

		// Fetch and store cluster UUID for health metrics during regular collection
		// This ensures AllSectionsHealthCollector has the correct UUID even without health=true requests
		if ok {
			// Check if we already have the cluster UUID cached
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
		}

		// Poll cycles are tracked automatically when MarkCollectionEnd is called
		// No ticker needed - each scrape from Prometheus receiver = one poll cycle

		// Only register other collectors if section is found and not health-only
		if !healthOnly && ok {
			checkCollect := func(c map[string]bool, f string) bool {
				val, exist := c[f]
				return !exist || (exist && val)
			}

			if checkCollect(config[section].Collect, "storage_containers") {
				log.Debugf("Register StorageContainersCollector")
				registry.MustRegister(nutanix.NewStorageContainersCollector(nutanixAPI))
			}
			if checkCollect(config[section].Collect, "hosts") {
				log.Debugf("Register HostsCollector")
				registry.MustRegister(nutanix.NewHostsCollector(nutanixAPI, collecthostnics))
			}
			if checkCollect(config[section].Collect, "cluster") {
				log.Debugf("Register ClusterCollector")
				registry.MustRegister(nutanix.NewClusterCollector(nutanixAPI))
			}
			if checkCollect(config[section].Collect, "vms") {
				log.Debugf("Register VmsCollector")
				registry.MustRegister(nutanix.NewVmsCollector(nutanixAPI, collectvmnics))
			}
			if checkCollect(config[section].Collect, "snapshots") {
				log.Debugf("Register Snapshots")
				registry.MustRegister(nutanix.NewSnapshotsCollector(nutanixAPI))
			}
			if checkCollect(config[section].Collect, "virtual_disks") {
				log.Debugf("Register VirtualDisksCollector")
				registry.MustRegister(nutanix.NewVirtualDisksCollector(nutanixAPI))
			}
		}

		h := promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
		// Track if HTTP response writing fails
		func() {
			defer func() {
				if r := recover(); r != nil {
					collectionSuccess = false
					log.Errorf("Panic while serving metrics: %v", r)
				}
			}()
			h.ServeHTTP(w, r)
		}()
	})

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
