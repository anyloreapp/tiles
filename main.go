package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/protomaps/go-pmtiles/pmtiles"
	_ "gocloud.dev/blob/s3blob"
)

const (
	defaultHTTPAddress         = ":8000"
	defaultMapName             = "Anylore"
	defaultCacheSizeMB         = 64
	defaultMaxConcurrency      = 16
	defaultRequestTimeout      = 10 * time.Second
	defaultReleasePollInterval = 30 * time.Second
	maxArchiveTileZoom         = 30
	maxRequestHeaderBytes      = 64 << 10
)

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
	shutdownContext, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	if isHealthcheckInvocation(os.Args[1:]) {
		if checkError := runHealthcheck(shutdownContext, os.Getenv("HTTP_ADDRESS")); checkError != nil {
			logger.Fatal(checkError)
		}
		return
	}

	if operationError := runServer(shutdownContext, logger); operationError != nil {
		logger.Fatal(operationError)
	}
}

// runServer выделен из main, чтобы все отложенные закрытия ресурсов гарантированно выполнялись при ошибке.
func runServer(shutdownContext context.Context, logger *log.Logger) error {
	serviceConfiguration, operationError := loadConfiguration()
	if operationError != nil {
		return operationError
	}
	var catalog regionCatalog
	if serviceConfiguration.activeReleaseKey == "" {
		catalog, operationError = loadRegionCatalog(serviceConfiguration.regionsFile, serviceConfiguration.archives)
		if operationError != nil {
			return operationError
		}
	}

	bucket, operationError := pmtiles.OpenBucket(shutdownContext, serviceConfiguration.bucketURL, serviceConfiguration.prefix)
	if operationError != nil {
		return operationError
	}
	defer bucket.Close()
	// Чтения активных запросов продолжаются до завершения плавной остановки HTTP.
	readingContext, stopReading := context.WithCancel(context.WithoutCancel(shutdownContext))
	defer stopReading()
	tileServer := newArchiveServer(readingContext, bucket, serviceConfiguration)

	var packages *packageService
	if serviceConfiguration.activeReleaseKey != "" {
		storage, storageError := openReleaseStorage(shutdownContext, serviceConfiguration.bucketURL)
		if storageError != nil {
			return storageError
		}
		defer storage.bucket.Close()

		manager := newReleaseManager(storage, serviceConfiguration.activeReleaseKey)
		manager.loadTimeout = serviceConfiguration.releaseLoadTimeout
		defer manager.close()

		checkingContext, cancelCheck := context.WithTimeout(shutdownContext, serviceConfiguration.releaseLoadTimeout)
		refreshError := manager.refresh(checkingContext)
		cancelCheck()
		if refreshError != nil {
			return fmt.Errorf("load active map release: %w", refreshError)
		}
		packages = &packageService{
			releases:  manager,
			tiles:     tileServer,
			publicURL: serviceConfiguration.publicURL,
			mapName:   serviceConfiguration.mapName,
		}
		pollContext, cancelPoll := context.WithCancel(shutdownContext)
		pollDone := make(chan struct{})
		go func() {
			defer close(pollDone)
			manager.poll(pollContext, serviceConfiguration.releasePollInterval, logger)
		}()
		defer func() {
			cancelPoll()
			<-pollDone
		}()
		logger.Printf("loaded map release %s", manager.current().catalog.Release)
	}

	handler := newApplicationHandler(
		tileServer,
		serviceConfiguration.archives,
		serviceConfiguration.aliases,
		catalog,
		packages,
		serviceConfiguration.requestTimeout,
		serviceConfiguration.maxConcurrency,
	)
	if len(serviceConfiguration.corsAllowedOrigins) > 0 {
		handler = withCORS(handler, serviceConfiguration.corsAllowedOrigins)
	}
	writeTimeout := max(15*time.Second, serviceConfiguration.requestTimeout+5*time.Second)
	httpServer := &http.Server{
		Addr:              serviceConfiguration.address,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    maxRequestHeaderBytes,
	}
	logger.Printf("listening on %s", serviceConfiguration.address)
	return runHTTPServer(shutdownContext, httpServer, httpServer.ListenAndServe)
}

func loadConfiguration() (configuration, error) {
	serviceConfiguration := configuration{
		address:             strings.TrimSpace(os.Getenv("HTTP_ADDRESS")),
		bucketURL:           strings.TrimSpace(os.Getenv("TILE_BUCKET_URL")),
		prefix:              strings.Trim(strings.TrimSpace(os.Getenv("TILE_PREFIX")), "/"),
		publicURL:           strings.TrimRight(strings.TrimSpace(os.Getenv("TILE_PUBLIC_URL")), "/"),
		regionsFile:         strings.TrimSpace(os.Getenv("TILE_REGIONS_FILE")),
		activeReleaseKey:    strings.TrimSpace(os.Getenv("TILE_ACTIVE_RELEASE_KEY")),
		releasePollInterval: defaultReleasePollInterval,
		releaseLoadTimeout:  releaseLoadTimeout,
		cacheSizeMB:         defaultCacheSizeMB,
		maxConcurrency:      defaultMaxConcurrency,
		requestTimeout:      defaultRequestTimeout,
		mapName:             strings.TrimSpace(os.Getenv("TILE_MAP_NAME")),
	}
	if serviceConfiguration.mapName == "" {
		serviceConfiguration.mapName = defaultMapName
	}
	if serviceConfiguration.address == "" {
		serviceConfiguration.address = defaultHTTPAddress
	}
	if serviceConfiguration.bucketURL == "" {
		return serviceConfiguration, errors.New("TILE_BUCKET_URL is required")
	}
	if serviceConfiguration.publicURL == "" {
		return serviceConfiguration, errors.New("TILE_PUBLIC_URL is required")
	}
	parsedURL, parseError := url.Parse(serviceConfiguration.publicURL)
	if parseError != nil ||
		(parsedURL.Scheme != "https" && parsedURL.Scheme != "http") ||
		parsedURL.Host == "" ||
		parsedURL.User != nil ||
		parsedURL.ForceQuery ||
		parsedURL.RawQuery != "" ||
		parsedURL.Fragment != "" {
		return serviceConfiguration, errors.New("TILE_PUBLIC_URL must be an absolute HTTP(S) URL")
	}
	if !strings.HasSuffix(parsedURL.Path, "/tiles") {
		return serviceConfiguration, errors.New("TILE_PUBLIC_URL must end with /tiles")
	}

	packageMode := serviceConfiguration.activeReleaseKey != ""
	if packageMode {
		if !validStorageKey(serviceConfiguration.activeReleaseKey) || serviceConfiguration.prefix != "" {
			return serviceConfiguration, errors.New("package mode requires a valid TILE_ACTIVE_RELEASE_KEY and empty TILE_PREFIX")
		}
		var durationError error
		serviceConfiguration.releasePollInterval, durationError = parseEnvDuration("TILE_RELEASE_POLL_INTERVAL", defaultReleasePollInterval, time.Second, time.Hour)
		if durationError != nil {
			return serviceConfiguration, durationError
		}
		serviceConfiguration.releaseLoadTimeout, durationError = parseEnvDuration("TILE_RELEASE_LOAD_TIMEOUT", releaseLoadTimeout, time.Second, 30*time.Minute)
		if durationError != nil {
			return serviceConfiguration, durationError
		}
	}

	seenArchives := make(map[string]struct{})
	rawArchives := strings.TrimSpace(os.Getenv("TILE_ARCHIVES"))
	if rawArchives != "" || !packageMode {
		for _, rawName := range strings.Split(rawArchives, ",") {
			name := strings.TrimSpace(rawName)
			if !isValidArchiveName(name) || name == "catalog" || (packageMode && name == "world") {
				return serviceConfiguration, fmt.Errorf("invalid archive name %q in TILE_ARCHIVES", name)
			}
			if hasMapKey(seenArchives, name) {
				return serviceConfiguration, fmt.Errorf("duplicate archive name %q", name)
			}
			seenArchives[name] = struct{}{}
			serviceConfiguration.archives = append(serviceConfiguration.archives, name)
		}
	}

	serviceConfiguration.aliases = make(map[string]string)
	if rawAliases := strings.TrimSpace(os.Getenv("TILE_ALIASES")); rawAliases != "" {
		for _, rawAlias := range strings.Split(rawAliases, ",") {
			trimmed := strings.TrimSpace(rawAlias)
			alias, target, hasSeparator := strings.Cut(trimmed, "=")
			if !hasSeparator {
				return serviceConfiguration, fmt.Errorf("invalid archive alias %q", rawAlias)
			}
			alias, target = strings.TrimSpace(alias), strings.TrimSpace(target)
			packageTarget := packageMode && target == "world"
			if !isValidArchiveName(alias) ||
				alias == "catalog" ||
				(packageMode && alias == "world") ||
				(!hasMapKey(seenArchives, target) && !packageTarget) ||
				hasMapKey(seenArchives, alias) ||
				serviceConfiguration.aliases[alias] != "" {
				return serviceConfiguration, fmt.Errorf("invalid archive alias %q", rawAlias)
			}
			serviceConfiguration.aliases[alias] = target
		}
	}

	var limitError error
	serviceConfiguration.cacheSizeMB, limitError = parseEnvInt("TILE_CACHE_SIZE_MB", defaultCacheSizeMB, 1, 4096)
	if limitError != nil {
		return serviceConfiguration, limitError
	}
	serviceConfiguration.maxConcurrency, limitError = parseEnvInt("TILE_MAX_CONCURRENCY", defaultMaxConcurrency, 1, 512)
	if limitError != nil {
		return serviceConfiguration, limitError
	}
	serviceConfiguration.requestTimeout, limitError = parseEnvDuration("TILE_REQUEST_TIMEOUT", defaultRequestTimeout, time.Second, 5*time.Minute)
	if limitError != nil {
		return serviceConfiguration, limitError
	}

	if rawOrigins := strings.TrimSpace(os.Getenv("TILE_CORS_ALLOWED_ORIGINS")); rawOrigins != "" {
		seenOrigin := make(map[string]struct{})
		for _, rawOrigin := range strings.Split(rawOrigins, ",") {
			origin := strings.TrimRight(strings.TrimSpace(rawOrigin), "/")
			if origin == "" {
				return serviceConfiguration, errors.New("empty entry in TILE_CORS_ALLOWED_ORIGINS")
			}
			if origin != "*" {
				parsedOrigin, originError := url.Parse(origin)
				if originError != nil ||
					(parsedOrigin.Scheme != "http" && parsedOrigin.Scheme != "https") ||
					parsedOrigin.Host == "" ||
					parsedOrigin.User != nil ||
					parsedOrigin.Path != "" ||
					parsedOrigin.ForceQuery ||
					parsedOrigin.RawQuery != "" ||
					parsedOrigin.Fragment != "" {
					return serviceConfiguration, fmt.Errorf("invalid origin %q in TILE_CORS_ALLOWED_ORIGINS", origin)
				}
			}
			if !hasMapKey(seenOrigin, origin) {
				seenOrigin[origin] = struct{}{}
				serviceConfiguration.corsAllowedOrigins = append(serviceConfiguration.corsAllowedOrigins, origin)
			}
		}
		if hasMapKey(seenOrigin, "*") && len(serviceConfiguration.corsAllowedOrigins) > 1 {
			return serviceConfiguration, errors.New("TILE_CORS_ALLOWED_ORIGINS cannot mix '*' with specific origins")
		}
	}
	return serviceConfiguration, nil
}

func parseEnvInt(name string, defaultValue, minimum, maximum int) (int, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return defaultValue, nil
	}
	parsed, operationError := strconv.Atoi(value)
	if operationError != nil || parsed < minimum || parsed > maximum {
		return 0, fmt.Errorf("%s must be between %d and %d", name, minimum, maximum)
	}
	return parsed, nil
}

func parseEnvDuration(name string, defaultValue, minimum, maximum time.Duration) (time.Duration, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return defaultValue, nil
	}
	parsed, operationError := time.ParseDuration(value)
	if operationError != nil || parsed < minimum || parsed > maximum {
		return 0, fmt.Errorf("%s must be between %s and %s", name, minimum, maximum)
	}
	return parsed, nil
}

func withCORS(next http.Handler, allowedOrigins []string) http.Handler {
	wildcard := len(allowedOrigins) == 1 && allowedOrigins[0] == "*"
	allowed := make(map[string]struct{}, len(allowedOrigins))
	for _, origin := range allowedOrigins {
		allowed[origin] = struct{}{}
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		origin := request.Header.Get("Origin")
		if !wildcard {
			writer.Header().Add("Vary", "Origin")
		}
		permittedOrigin := origin != "" && (wildcard || hasMapKey(allowed, origin))
		// При wildcard '*' отправляем Access-Control-Allow-Origin даже без заголовка Origin,
		// чтобы CDN без Vary: Origin не закэшировал иммутабельный тайл без CORS-заголовков.
		if wildcard && request.Method != http.MethodOptions {
			writer.Header().Set("Access-Control-Allow-Origin", "*")
			writer.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
			writer.Header().Set("Access-Control-Allow-Headers", "If-None-Match, If-Modified-Since")
			writer.Header().Set("Access-Control-Expose-Headers", "ETag, X-Map-Release")
			writer.Header().Set("Access-Control-Max-Age", "86400")
		} else if permittedOrigin {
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
			if !permittedOrigin {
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
	return newBoundedHandler(tileServer, archives, aliases, catalog, defaultRequestTimeout, defaultMaxConcurrency)
}

func newBoundedHandler(tileServer tileHandler, archives []string, aliases map[string]string, catalog regionCatalog, timeout time.Duration, concurrency int) http.Handler {
	return newApplicationHandler(tileServer, archives, aliases, catalog, nil, timeout, concurrency)
}

func newApplicationHandler(tileServer tileHandler, archives []string, aliases map[string]string, catalog regionCatalog, packages *packageService, timeout time.Duration, concurrency int) http.Handler {
	if concurrency < 1 {
		concurrency = 1
	}
	// Слот захватываем до http.TimeoutHandler, чтобы перегрузка сразу возвращала 503 без
	// лишних горутин и буферов, но освобождаем внутри обработчика — даже после истечения timeout.
	readingSlots := make(chan struct{}, concurrency)
	timeoutHandler := http.TimeoutHandler(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		defer func() { <-readingSlots }()
		if packages != nil {
			if route, matched := parsePackageRoute(request.URL.Path, nil); matched {
				packages.serveRoute(writer, request, route)
				return
			}
		}
		if request.URL.Path == "/objects/nearby" {
			serveNearby(writer, request, tileServer, catalog)
			return
		}
		tileServer.ServeHTTP(writer, request)
	}), timeout, "tile request timed out\n")

	runBounded := func(writer http.ResponseWriter, request *http.Request) {
		select {
		case readingSlots <- struct{}{}:
		default:
			writer.Header().Set("Cache-Control", "no-store")
			writer.Header().Set("Retry-After", "1")
			http.Error(writer, "tile service is busy", http.StatusServiceUnavailable)
			return
		}
		timeoutHandler.ServeHTTP(writer, request)
	}

	allowed := make(map[string]string, len(archives)+len(aliases))
	archiveNames := make([]string, len(archives))
	copy(archiveNames, archives)
	for _, name := range archiveNames {
		allowed[name] = name
	}
	for alias, target := range aliases {
		allowed[alias] = target
	}

	// В режиме именованных архивов метаданные неизменны за время жизни процесса: кодируем их один раз.
	staticCatalogJSON, hasStaticCatalog := encodedJSON{}, false
	staticRegionsJSON, hasStaticRegions := encodedJSON{}, false
	var packageCatalogTiles []string
	if packages == nil {
		if encoded, encodeError := encodeJSON(map[string][]string{"tiles": archiveNames}); encodeError == nil {
			staticCatalogJSON, hasStaticCatalog = encoded, true
		}
		if encoded, encodeError := encodeJSON(catalog); encodeError == nil {
			staticRegionsJSON, hasStaticRegions = encoded, true
		}
	} else {
		packageCatalogTiles = make([]string, 0, len(archiveNames)+1)
		packageCatalogTiles = append(packageCatalogTiles, archiveNames...)
		packageCatalogTiles = append(packageCatalogTiles, "world")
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
				current := packages.releases.current()
				if current == nil {
					writer.Header().Set("Cache-Control", "no-store")
					http.Error(writer, "map release is not ready", http.StatusServiceUnavailable)
					return
				}
				serveMapJSON(writer, request, map[string]any{
					"tiles":   packageCatalogTiles,
					"release": current.catalog.Release,
				}, false)
				return
			}
			if hasStaticCatalog {
				serveEncodedJSON(writer, request, staticCatalogJSON, false)
				return
			}
			serveMapJSON(writer, request, map[string][]string{"tiles": archiveNames}, false)
			return
		}
		if packages != nil {
			if route, matched := parsePackageRoute(request.URL.Path, aliases); matched {
				if route.kind == packageRouteInvalid {
					http.NotFound(writer, request)
					return
				}
				writer.Header().Set("Cache-Control", "no-store")
				runBounded(writer, rewriteRequestPath(request, route.canonicalPath))
				return
			}
		}
		if request.URL.Path == "/regions" {
			if hasStaticRegions {
				serveEncodedJSON(writer, request, staticRegionsJSON, false)
				return
			}
			serveMapJSON(writer, request, catalog, false)
			return
		}
		if request.URL.Path == "/objects/nearby" {
			runBounded(writer, request)
			return
		}
		path, valid := archivePath(request.URL.Path, allowed)
		if !valid {
			http.NotFound(writer, request)
			return
		}
		runBounded(writer, rewriteRequestPath(request, path))
	})
}

// rewriteRequestPath поверхностно копирует Request и URL, избегая глубокого клонирования заголовков на каждом тайле.
func rewriteRequestPath(request *http.Request, canonicalPath string) *http.Request {
	if request.URL.Path == canonicalPath && request.URL.RawPath == "" {
		return request
	}
	forwarded := *request
	forwardedURL := *request.URL
	forwardedURL.Path = canonicalPath
	forwardedURL.RawPath = ""
	forwarded.URL = &forwardedURL
	return &forwarded
}

func archivePath(requestPath string, allowed map[string]string) (string, bool) {
	remainder, hasPrefix := strings.CutPrefix(requestPath, "/tiles/")
	if !hasPrefix || remainder == "" {
		return "", false
	}
	name, rest, hasSlash := strings.Cut(remainder, "/")
	target := allowed[name]
	if target == "" {
		return "", false
	}
	if !hasSlash {
		return "/" + target + ".json", true
	}
	zoomText, rest, hasSecondSlash := strings.Cut(rest, "/")
	if !hasSecondSlash {
		return "", false
	}
	columnText, rowSegment, hasThirdSlash := strings.Cut(rest, "/")
	if !hasThirdSlash || strings.ContainsRune(rowSegment, '/') {
		return "", false
	}
	rowText := strings.TrimSuffix(rowSegment, ".mvt")
	if _, _, _, valid := parseTileCoordinates(zoomText, columnText, rowText, maxArchiveTileZoom); !valid {
		return "", false
	}
	return "/" + target + "/" + zoomText + "/" + columnText + "/" + rowText + ".mvt", true
}

func parseTileCoordinates(zoomText, columnText, rowText string, maxZoom uint8) (uint8, uint32, uint32, bool) {
	if !isASCIIUnsignedDigits(zoomText) || !isASCIIUnsignedDigits(columnText) || !isASCIIUnsignedDigits(rowText) {
		return 0, 0, 0, false
	}
	zoom, zoomError := strconv.ParseUint(zoomText, 10, 8)
	column, columnError := strconv.ParseUint(columnText, 10, 32)
	row, rowError := strconv.ParseUint(rowText, 10, 32)
	if zoomError != nil || columnError != nil || rowError != nil || zoom > uint64(maxZoom) {
		return 0, 0, 0, false
	}
	limit := uint64(1) << zoom
	if column >= limit || row >= limit {
		return 0, 0, 0, false
	}
	return uint8(zoom), uint32(column), uint32(row), true
}

func isASCIIUnsignedDigits(value string) bool {
	if value == "" {
		return false
	}
	for index := 0; index < len(value); index++ {
		if value[index] < '0' || value[index] > '9' {
			return false
		}
	}
	return true
}
