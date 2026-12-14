package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paulmach/orb"
	"github.com/paulmach/orb/maptile"
	"github.com/protomaps/go-pmtiles/pmtiles"
)

type interceptedBucket struct {
	pmtiles.Bucket
	intercept func(context.Context, string, int64, int64, string) (io.ReadCloser, string, int, error)
}

func (bucket interceptedBucket) NewRangeReaderEtag(readingContext context.Context, key string, offset, length int64, entityTag string) (io.ReadCloser, string, int, error) {
	return bucket.intercept(readingContext, key, offset, length, entityTag)
}

func testArchiveServer(testCase *testing.T, bucket pmtiles.Bucket, timeout time.Duration) *archiveServer {
	return newArchiveServer(testCase.Context(), bucket, configuration{publicURL: "https://example.test/tiles", cacheSizeMB: 8, requestTimeout: timeout, maxConcurrency: 1})
}

func TestDirectoryFailureDoesNotBecomeEmptyCoverage(testCase *testing.T) {
	location := orb.Point{0, 1}
	left := maptile.At(orb.Point{-0.0002, 1}, 14)
	right := maptile.At(orb.Point{0.0002, 1}, 14)
	catalog := testPackageCatalog("release-a", "g5-15-15", "g5-16-15")
	directory := testCase.TempDir()
	writeTestPackage(testCase, directory, catalog, "g5-15-15", "release-a", left, testPackagePayload(testCase, left, location, "left"))
	payload := testPackagePayload(testCase, right, location, "right")
	writeTestPackage(testCase, directory, catalog, "g5-16-15", "release-a", right, payload)
	definition := catalog.Packages["g5-16-15"]
	archivePath := filepath.Join(directory, definition.Archive.Key)
	contents, readError := os.ReadFile(archivePath)
	if readError != nil {
		testCase.Fatal(readError)
	}
	header, headerError := pmtiles.DeserializeHeader(contents)
	if headerError != nil {
		testCase.Fatal(headerError)
	}
	// Переносим запись тайла в листовой индекс, который читается отдельным диапазоном.
	leaf := contents[header.RootOffset : header.RootOffset+header.RootLength]
	root := pmtiles.SerializeEntries([]pmtiles.EntryV3{{TileID: pmtiles.ZxyToID(14, right.X, right.Y), Length: uint32(len(leaf))}}, pmtiles.Gzip)
	header.LeafDirectoryLength = uint64(len(leaf))
	header.RootLength = uint64(len(root))
	header.TileDataOffset += uint64(len(leaf))
	archive := append(bytes.Clone(contents[:header.LeafDirectoryOffset]), leaf...)
	archive = append(archive, payload...)
	copy(archive, pmtiles.SerializeHeader(header))
	copy(archive[header.RootOffset:], root)
	if writeError := os.WriteFile(archivePath, archive, 0600); writeError != nil {
		testCase.Fatal(writeError)
	}
	definition.Archive.Bytes = int64(len(archive))
	definition.Archive.SHA256 = fmt.Sprintf("%x", sha256.Sum256(archive))
	writeTestCatalog(testCase, directory, catalog, true)
	storage, openError := openReleaseStorage(testCase.Context(), "file://"+directory)
	if openError != nil {
		testCase.Fatal(openError)
	}
	defer storage.bucket.Close()
	manager := newReleaseManager(storage, "active.json")
	defer manager.close()
	if refreshError := manager.refresh(testCase.Context()); refreshError != nil {
		testCase.Fatal(refreshError)
	}
	files := pmtiles.NewFileBucket(directory)
	var failing atomic.Bool
	failing.Store(true)
	bucket := interceptedBucket{Bucket: files, intercept: func(readingContext context.Context, key string, offset, length int64, entityTag string) (io.ReadCloser, string, int, error) {
		if key == definition.Archive.Key && offset == int64(header.LeafDirectoryOffset) && failing.Load() {
			return nil, "", 503, errors.New("temporary storage failure")
		}
		return files.NewRangeReaderEtag(readingContext, key, offset, length, entityTag)
	}}
	backend := testArchiveServer(testCase, bucket, time.Second)
	service := &packageService{releases: manager, tiles: backend, publicURL: backend.publicURL}
	handler := newApplicationHandler(backend, nil, nil, regionCatalog{}, service, time.Second, 1)
	tilePath := fmt.Sprintf("/tiles/world/release-a/14/%d/%d.mvt", right.X, right.Y)
	query := "/objects/nearby?latitude=1&longitude=0&radius=100&release=release-a"
	for _, path := range []string{tilePath, query} {
		response := requestPackage(testCase, handler, "GET", path)
		if response.Code != 502 || response.Header().Get("Cache-Control") != "no-store" || bytes.Contains(response.Body.Bytes(), []byte("objects")) {
			testCase.Fatalf("storage error hidden: %s %d %v %s", path, response.Code, response.Header(), response.Body)
		}
	}
	failing.Store(false)
	if response := requestPackage(testCase, handler, "GET", tilePath); response.Code != 200 || !bytes.Equal(response.Body.Bytes(), payload) {
		testCase.Fatalf("retry: %d", response.Code)
	}
	if response := requestPackage(testCase, handler, "GET", query); response.Code != 200 || !bytes.Contains(response.Body.Bytes(), []byte("osm:way:123")) {
		testCase.Fatalf("search: %d %s", response.Code, response.Body)
	}
	missing := fmt.Sprintf("/tiles/world/release-a/14/%d/%d.mvt", right.X, right.Y+1)
	if response := requestPackage(testCase, handler, "GET", missing); response.Code != 204 {
		testCase.Fatalf("absent tile: %d", response.Code)
	}
}

type stalledBody struct{ context context.Context }

func (body stalledBody) Read(buffer []byte) (int, error) {
	<-body.context.Done()
	return 0, body.context.Err()
}
func (body stalledBody) Close() error { return nil }

func TestDirectoryDeadlineReleasesRequestSlot(testCase *testing.T) {
	for _, delayBody := range []bool{true, false} {
		testCase.Run(fmt.Sprintf("body=%t", delayBody), func(testCase *testing.T) {
			var calls atomic.Int32
			data := testDirectoryBytes()
			bucket := interceptedBucket{intercept: func(readingContext context.Context, key string, offset, length int64, entityTag string) (io.ReadCloser, string, int, error) {
				if calls.Add(1) == 1 {
					if _, present := readingContext.Deadline(); !present {
						return nil, "", 500, errors.New("no deadline")
					}
					if delayBody {
						return stalledBody{readingContext}, "", 206, nil
					}
					<-readingContext.Done()
					return nil, "", 503, readingContext.Err()
				}
				if offset == 0 {
					return io.NopCloser(bytes.NewReader(data)), "", 206, nil
				}
				return io.NopCloser(bytes.NewReader([]byte{1})), "", 206, nil
			}}
			backend := testArchiveServer(testCase, bucket, 50*time.Millisecond)
			handler := newBoundedHandler(backend, []string{"sample"}, nil, regionCatalog{}, 20*time.Millisecond, 1)
			response := requestPackage(testCase, handler, "GET", "/tiles/sample/0/0/0")
			if response.Code != 503 {
				testCase.Fatalf("timeout status: %d", response.Code)
			}
			deadline := time.Now().Add(time.Second)
			for time.Now().Before(deadline) {
				response = requestPackage(testCase, handler, "GET", "/tiles/sample/0/0/0")
				if response.Code == 200 {
					return
				}
				time.Sleep(time.Millisecond)
			}
			testCase.Fatalf("slot remained occupied: %d %s", response.Code, response.Body)
		})
	}
}

func testDirectoryBytes() []byte {
	entries := pmtiles.SerializeEntries([]pmtiles.EntryV3{{Length: 1, RunLength: 1}}, pmtiles.NoCompression)
	header := pmtiles.HeaderV3{SpecVersion: 3, TileType: pmtiles.Mvt, RootOffset: 127, RootLength: uint64(len(entries)), InternalCompression: pmtiles.NoCompression, TileDataOffset: 16384, TileDataLength: 1}
	return append(pmtiles.SerializeHeader(header), entries...)
}

func TestDirectoryCancellationIsIndependentAndBounded(testCase *testing.T) {
	started := make(chan struct{})
	proceed := make(chan struct{})
	var calls atomic.Int32
	bucket := interceptedBucket{intercept: func(readingContext context.Context, key string, offset, length int64, entityTag string) (io.ReadCloser, string, int, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-readingContext.Done():
			return nil, "", 503, readingContext.Err()
		case <-proceed:
			return io.NopCloser(bytes.NewReader(testDirectoryBytes())), "", 206, nil
		}
	}}
	backend := testArchiveServer(testCase, bucket, time.Second)
	requestContext, cancel := context.WithCancel(testCase.Context())
	defer cancel()
	result := make(chan error, 1)
	key := directoryKey{archive: "sample"}
	go func() { _, operationError := backend.directory(requestContext, key); result <- operationError }()
	<-started
	if _, operationError := backend.directory(testCase.Context(), directoryKey{archive: "other"}); !errors.Is(operationError, errDirectoryBusy) {
		testCase.Fatal(operationError)
	}
	second := make(chan error, 1)
	go func() { _, operationError := backend.directory(testCase.Context(), key); second <- operationError }()
	cancel()
	if operationError := <-result; !errors.Is(operationError, context.Canceled) {
		testCase.Fatalf("client cancellation: %v", operationError)
	}
	close(proceed)
	if operationError := <-second; operationError != nil || calls.Load() != 1 {
		testCase.Fatalf("shared read: %v, calls %d", operationError, calls.Load())
	}
}

func TestDirectoryDecodeRejectsTruncation(testCase *testing.T) {
	expected := []pmtiles.EntryV3{{TileID: 10, Length: 40, RunLength: 2}, {TileID: 15, Offset: 40, Length: 50, RunLength: 1}}
	for _, compression := range []pmtiles.Compression{pmtiles.Gzip, pmtiles.NoCompression} {
		payload := pmtiles.SerializeEntries(expected, compression)
		entries, operationError := decodeArchiveDirectory(payload, compression)
		if operationError != nil || !slices.Equal(entries, expected) {
			testCase.Fatalf("decode: %v %v", entries, operationError)
		}
		for length := 0; length < len(payload); length++ {
			if _, operationError := decodeArchiveDirectory(payload[:length], compression); operationError == nil {
				testCase.Fatalf("accepted %d bytes", length)
			}
		}
	}
}

func TestArchiveRangeRecoveryWithObjectStorage(testCase *testing.T) {
	testCase.Setenv("AWS_ACCESS_KEY_ID", "test")
	testCase.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	testCase.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	testCase.Setenv("AWS_MAX_ATTEMPTS", "1")
	var unavailable atomic.Bool
	unavailable.Store(true)
	var revision atomic.Int32
	revision.Store(1)
	var rootReads atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/maps/prefix/sample.pmtiles" || request.Header.Get("Range") == "" {
			testCase.Errorf("unexpected range: %s %s", request.URL.Path, request.Header.Get("Range"))
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		if request.Header.Get("Range") == "bytes=0-16383" {
			rootReads.Add(1)
		}
		if unavailable.Load() {
			writer.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		version := revision.Load()
		writer.Header().Set("ETag", fmt.Sprintf(`"v%d"`, version))
		archive := make([]byte, 16385)
		copy(archive, testDirectoryBytes())
		archive[16384] = byte(version)
		http.ServeContent(writer, request, "sample.pmtiles", time.Time{}, bytes.NewReader(archive))
	}))
	defer endpoint.Close()
	bucket, openError := pmtiles.OpenBucket(testCase.Context(), "s3://maps?region=us-east-1&use_path_style=true&endpoint="+url.QueryEscape(endpoint.URL), "prefix")
	if openError != nil {
		testCase.Fatal(openError)
	}
	defer bucket.Close()
	backend := testArchiveServer(testCase, bucket, 2*time.Second)
	handler := newHandler(backend, []string{"sample"}, nil, regionCatalog{})
	get := func() *httptest.ResponseRecorder {
		return requestPackage(testCase, handler, "GET", "/tiles/sample/0/0/0.mvt")
	}
	if response := get(); response.Code != 502 || response.Header().Get("Cache-Control") != "no-store" {
		testCase.Fatalf("unavailable root: %d %v", response.Code, response.Header())
	}
	unavailable.Store(false)
	// Повторные попытки при 503 зависят от версии клиента S3. Считаем только успешные загрузки.
	rootReads.Store(0)
	for _, version := range []int32{1, 1, 2} {
		revision.Store(version)
		response := get()
		if response.Code != 200 || !bytes.Equal(response.Body.Bytes(), []byte{byte(version)}) {
			testCase.Fatalf("version %d: status=%d tile=%v", version, response.Code, response.Body.Bytes())
		}
	}
	if rootReads.Load() != 2 {
		testCase.Fatalf("root reads=%d, want recovery and ETag refresh", rootReads.Load())
	}
}
