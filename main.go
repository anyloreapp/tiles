package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/protomaps/go-pmtiles/pmtiles"
	_ "gocloud.dev/blob/s3blob"
)

var archiveNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
var coordinatePattern = regexp.MustCompile(`^[0-9]+$`)

type configuration struct {
	address             string
	bucketURL           string
	prefix              string
	publicURL           string
	archives            []string
	aliases             map[string]string
	regionsFile         string
	activeReleaseKey    string
	releasePollInterval time.Duration
	releaseLoadTimeout  time.Duration
	cacheSizeMB         int
	maxConcurrency      int
	requestTimeout      time.Duration
	corsAllowedOrigins  []string
	mapName             string
}

func main() {
	logger := log.New(os.Stdout, "tiles: ", log.LstdFlags)
	config, err := loadConfiguration()
	if err != nil {
		logger.Fatal(err)
	}
	var catalog regionCatalog
	if config.activeReleaseKey == "" {
		catalog, err = loadRegionCatalog(config.regionsFile, config.archives)
		if err != nil {
			logger.Fatal(err)
		}
	}
	shutdownContext, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	tileServer, err := pmtiles.NewServer(config.bucketURL, config.prefix, logger, config.cacheSizeMB, config.publicURL)
	if err != nil {
		logger.Fatal(err)
	}
	tileServer.Start()
	var packages *packageService
	if config.activeReleaseKey != "" {
		storage, err := openReleaseStorage(shutdownContext, config.bucketURL)
		if err != nil {
			logger.Fatal(err)
		}
		defer storage.bucket.Close()
		manager := newReleaseManager(storage, config.activeReleaseKey)
		manager.loadTimeout = config.releaseLoadTimeout
		defer manager.close()
		checkingContext, cancel := context.WithTimeout(shutdownContext, config.releaseLoadTimeout)
		err = manager.refresh(checkingContext)
		cancel()
		if err != nil {
			logger.Fatalf("load active map release: %v", err)
		}
		packages = &packageService{releases: manager, tiles: tileServer, publicURL: config.publicURL, mapName: config.mapName}
		pollContext, cancelPoll := context.WithCancel(shutdownContext)
		pollDone := make(chan struct{})
		go func() { defer close(pollDone); manager.poll(pollContext, config.releasePollInterval, logger) }()
		defer func() { cancelPoll(); <-pollDone }()
		logger.Printf("loaded map release %s", manager.current().catalog.Release)
	}

	handler := newApplicationHandler(tileServer, config.archives, config.aliases, catalog, packages, config.requestTimeout, config.maxConcurrency)
	if len(config.corsAllowedOrigins) > 0 {
		handler = withCORS(handler, config.corsAllowedOrigins)
	}
	writeTimeout := max(15*time.Second, config.requestTimeout+5*time.Second)
	httpServer := &http.Server{
		Addr:              config.address,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       60 * time.Second,
	}
	logger.Printf("listening on %s", config.address)
	if err := runHTTPServer(shutdownContext, httpServer, httpServer.ListenAndServe); err != nil {
		logger.Fatal(err)
	}
}

func loadConfiguration() (configuration, error) {
	config := configuration{
		address:             os.Getenv("HTTP_ADDRESS"),
		bucketURL:           strings.TrimSpace(os.Getenv("TILE_BUCKET_URL")),
		prefix:              strings.Trim(strings.TrimSpace(os.Getenv("TILE_PREFIX")), "/"),
		publicURL:           strings.TrimRight(strings.TrimSpace(os.Getenv("TILE_PUBLIC_URL")), "/"),
		regionsFile:         strings.TrimSpace(os.Getenv("TILE_REGIONS_FILE")),
		activeReleaseKey:    strings.TrimSpace(os.Getenv("TILE_ACTIVE_RELEASE_KEY")),
		releasePollInterval: 30 * time.Second,
		releaseLoadTimeout:  releaseLoadTimeout,
		cacheSizeMB:         64,
		maxConcurrency:      16,
		requestTimeout:      10 * time.Second,
		mapName:             strings.TrimSpace(os.Getenv("TILE_MAP_NAME")),
	}
	if config.mapName == "" {
		config.mapName = "Anylore"
	}
	if config.address == "" {
		config.address = ":8000"
	}
	if config.bucketURL == "" {
		return config, errors.New("TILE_BUCKET_URL is required")
	}
	if config.publicURL == "" {
		return config, errors.New("TILE_PUBLIC_URL is required")
	}
	parsedURL, err := url.Parse(config.publicURL)
	if err != nil || (parsedURL.Scheme != "https" && parsedURL.Scheme != "http") || parsedURL.Host == "" || parsedURL.RawQuery != "" || parsedURL.Fragment != "" {
		return config, errors.New("TILE_PUBLIC_URL must be an absolute HTTP(S) URL")
	}
	if !strings.HasSuffix(parsedURL.Path, "/tiles") {
		return config, errors.New("TILE_PUBLIC_URL must end with /tiles")
	}
	if config.activeReleaseKey != "" {
		if !validStorageKey(config.activeReleaseKey) || config.prefix != "" {
			return config, errors.New("package mode requires a valid TILE_ACTIVE_RELEASE_KEY and empty TILE_PREFIX")
		}
		if value := strings.TrimSpace(os.Getenv("TILE_RELEASE_POLL_INTERVAL")); value != "" {
			interval, err := time.ParseDuration(value)
			if err != nil || interval < time.Second || interval > time.Hour {
				return config, errors.New("TILE_RELEASE_POLL_INTERVAL must be between 1s and 1h")
			}
			config.releasePollInterval = interval
		}
		if value := strings.TrimSpace(os.Getenv("TILE_RELEASE_LOAD_TIMEOUT")); value != "" {
			duration, err := time.ParseDuration(value)
			if err != nil || duration < time.Second || duration > 30*time.Minute {
				return config, errors.New("TILE_RELEASE_LOAD_TIMEOUT must be between 1s and 30m")
			}
			config.releaseLoadTimeout = duration
		}
	}

	seen := make(map[string]bool)
	for _, rawName := range strings.Split(os.Getenv("TILE_ARCHIVES"), ",") {
		name := strings.TrimSpace(rawName)
		if name == "" && config.activeReleaseKey != "" && strings.TrimSpace(os.Getenv("TILE_ARCHIVES")) == "" {
			continue
		}
		if !archiveNamePattern.MatchString(name) || name == "catalog" || (config.activeReleaseKey != "" && name == "world") {
			return config, fmt.Errorf("invalid archive name %q in TILE_ARCHIVES", name)
		}
		if seen[name] {
			return config, fmt.Errorf("duplicate archive name %q", name)
		}
		seen[name] = true
		config.archives = append(config.archives, name)
	}
	config.aliases = make(map[string]string)
	for _, rawAlias := range strings.Split(strings.TrimSpace(os.Getenv("TILE_ALIASES")), ",") {
		if rawAlias == "" {
			continue
		}
		pair := strings.SplitN(strings.TrimSpace(rawAlias), "=", 2)
		if len(pair) != 2 {
			return config, fmt.Errorf("invalid archive alias %q", rawAlias)
		}
		alias, target := strings.TrimSpace(pair[0]), strings.TrimSpace(pair[1])
		packageTarget := config.activeReleaseKey != "" && target == "world"
		if !archiveNamePattern.MatchString(alias) || alias == "catalog" || (config.activeReleaseKey != "" && alias == "world") || (!seen[target] && !packageTarget) || seen[alias] || config.aliases[alias] != "" {
			return config, fmt.Errorf("invalid archive alias %q", rawAlias)
		}
		config.aliases[alias] = target
	}
	if value := strings.TrimSpace(os.Getenv("TILE_CACHE_SIZE_MB")); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 || parsed > 4096 {
			return config, errors.New("TILE_CACHE_SIZE_MB must be between 1 and 4096")
		}
		config.cacheSizeMB = parsed
	}
	if value := strings.TrimSpace(os.Getenv("TILE_MAX_CONCURRENCY")); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 || parsed > 512 {
			return config, errors.New("TILE_MAX_CONCURRENCY must be between 1 and 512")
		}
		config.maxConcurrency = parsed
	}
	if value := strings.TrimSpace(os.Getenv("TILE_REQUEST_TIMEOUT")); value != "" {
		duration, err := time.ParseDuration(value)
		if err != nil || duration < time.Second || duration > 5*time.Minute {
			return config, errors.New("TILE_REQUEST_TIMEOUT must be between 1s and 5m")
		}
		config.requestTimeout = duration
	}
	if rawOrigins := strings.TrimSpace(os.Getenv("TILE_CORS_ALLOWED_ORIGINS")); rawOrigins != "" {
		seenOrigin := make(map[string]bool)
		for _, rawOrigin := range strings.Split(rawOrigins, ",") {
			origin := strings.TrimRight(strings.TrimSpace(rawOrigin), "/")
			if origin == "" {
				return config, errors.New("empty entry in TILE_CORS_ALLOWED_ORIGINS")
			}
			if origin != "*" {
				parsedOrigin, err := url.Parse(origin)
				if err != nil || (parsedOrigin.Scheme != "http" && parsedOrigin.Scheme != "https") ||
					parsedOrigin.Host == "" || parsedOrigin.Path != "" || parsedOrigin.RawQuery != "" || parsedOrigin.Fragment != "" {
					return config, fmt.Errorf("invalid origin %q in TILE_CORS_ALLOWED_ORIGINS", origin)
				}
			}
			if !seenOrigin[origin] {
				seenOrigin[origin] = true
				config.corsAllowedOrigins = append(config.corsAllowedOrigins, origin)
			}
		}
		if seenOrigin["*"] && len(config.corsAllowedOrigins) > 1 {
			return config, errors.New("TILE_CORS_ALLOWED_ORIGINS cannot mix '*' with specific origins")
		}
	}
	return config, nil
}

func withCORS(next http.Handler, allowedOrigins []string) http.Handler {
	wildcard := len(allowedOrigins) == 1 && allowedOrigins[0] == "*"
	allowed := make(map[string]bool, len(allowedOrigins))
	for _, origin := range allowedOrigins {
		allowed[origin] = true
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		origin := request.Header.Get("Origin")
		if !wildcard {
			writer.Header().Add("Vary", "Origin")
		}
		permitted := origin != "" && (wildcard || allowed[origin])
		if permitted {
			if wildcard {
				writer.Header().Set("Access-Control-Allow-Origin", "*")
			} else {
				writer.Header().Set("Access-Control-Allow-Origin", origin)
			}
			writer.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
			writer.Header().Set("Access-Control-Allow-Headers", "If-None-Match, If-Modified-Since")
			writer.Header().Set("Access-Control-Expose-Headers", "ETag, X-Map-Release")
			writer.Header().Set("Access-Control-Max-Age", "86400")
		}
		if request.Method == http.MethodOptions {
			writer.Header().Set("X-Robots-Tag", "noindex, nofollow")
			if !permitted {
				http.Error(writer, "origin not allowed", http.StatusForbidden)
				return
			}
			writer.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(writer, request)
	})
}

type tileHandler interface {
	ServeHTTP(http.ResponseWriter, *http.Request) int
}

func newHandler(tileServer tileHandler, archives []string, aliases map[string]string, catalog regionCatalog) http.Handler {
	return newBoundedHandler(tileServer, archives, aliases, catalog, 10*time.Second, 16)
}

func newBoundedHandler(tileServer tileHandler, archives []string, aliases map[string]string, catalog regionCatalog, timeout time.Duration, concurrency int) http.Handler {
	return newApplicationHandler(tileServer, archives, aliases, catalog, nil, timeout, concurrency)
}

func newApplicationHandler(tileServer tileHandler, archives []string, aliases map[string]string, catalog regionCatalog, packages *packageService, timeout time.Duration, concurrency int) http.Handler {
	// Занятый слот освобождает сам обработчик, даже если клиент уже получил timeout.
	// Поэтому медленное хранилище не порождает неограниченное число фоновых чтений.
	reading := make(chan struct{}, concurrency)
	bounded := http.TimeoutHandler(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		select {
		case reading <- struct{}{}:
			defer func() { <-reading }()
		default:
			writer.Header().Set("Retry-After", "1")
			http.Error(writer, "tile service is busy", http.StatusServiceUnavailable)
			return
		}
		if packages != nil {
			if _, matches := packageRoute(request.URL.Path, nil); matches {
				packages.ServeHTTP(writer, request)
				return
			}
		}
		if request.URL.Path == "/objects/nearby" {
			serveNearby(writer, request, tileServer, catalog)
			return
		}
		tileServer.ServeHTTP(writer, request)
	}), timeout, "tile request timed out\n")
	allowed := make(map[string]string, len(archives)+len(aliases))
	for _, name := range archives {
		allowed[name] = name
	}
	for alias, target := range aliases {
		allowed[alias] = target
	}

	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("X-Robots-Tag", "noindex, nofollow")
		if request.Method != http.MethodGet && request.Method != http.MethodHead {
			writer.Header().Set("Allow", "GET, HEAD")
			http.Error(writer, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if request.URL.Path == "/healthz" {
			writer.WriteHeader(http.StatusNoContent)
			return
		}
		if request.URL.Path == "/tiles/catalog" {
			if packages != nil {
				serveMapJSON(writer, request, map[string]any{"tiles": append(append([]string{}, archives...), "world"), "release": packages.releases.current().catalog.Release}, false)
				return
			}
			writer.Header().Set("Content-Type", "application/json")
			if request.Method == http.MethodHead {
				return
			}
			_ = json.NewEncoder(writer).Encode(map[string][]string{"tiles": archives})
			return
		}
		if packages != nil {
			if path, matches := packageRoute(request.URL.Path, aliases); matches {
				writer.Header().Set("Cache-Control", "no-store")
				forwarded := request.Clone(request.Context())
				forwarded.URL.Path, forwarded.URL.RawPath = path, ""
				bounded.ServeHTTP(writer, forwarded)
				return
			}
		}
		if request.URL.Path == "/regions" {
			writer.Header().Set("Content-Type", "application/json")
			if request.Method == http.MethodHead {
				return
			}
			_ = json.NewEncoder(writer).Encode(catalog)
			return
		}
		if request.URL.Path == "/objects/nearby" {
			bounded.ServeHTTP(writer, request)
			return
		}
		path, ok := archivePath(request.URL.Path, allowed)
		if !ok {
			http.NotFound(writer, request)
			return
		}
		forwarded := request.Clone(request.Context())
		forwarded.URL.Path = path
		forwarded.URL.RawPath = ""
		bounded.ServeHTTP(writer, forwarded)
	})
}

func archivePath(requestPath string, allowed map[string]string) (string, bool) {
	if !strings.HasPrefix(requestPath, "/tiles/") {
		return "", false
	}
	parts := strings.Split(strings.TrimPrefix(requestPath, "/tiles/"), "/")
	if len(parts) == 1 && allowed[parts[0]] != "" {
		return "/" + allowed[parts[0]] + ".json", true
	}
	if len(parts) != 4 || allowed[parts[0]] == "" {
		return "", false
	}
	parts[0] = allowed[parts[0]]
	parts[3] = strings.TrimSuffix(parts[3], ".mvt")
	if !validCoordinates(parts[1], parts[2], parts[3]) {
		return "", false
	}
	return "/" + strings.Join(parts, "/") + ".mvt", true
}

func validCoordinates(zoom, horizontal, vertical string) bool {
	for _, coordinate := range []string{zoom, horizontal, vertical} {
		if !coordinatePattern.MatchString(coordinate) {
			return false
		}
	}
	z, zError := strconv.ParseUint(zoom, 10, 8)
	x, xError := strconv.ParseUint(horizontal, 10, 32)
	y, yError := strconv.ParseUint(vertical, 10, 32)
	if zError != nil || xError != nil || yError != nil || z > 30 {
		return false
	}
	return x < uint64(1)<<z && y < uint64(1)<<z
}
