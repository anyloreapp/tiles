package main

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"time"

	"github.com/protomaps/go-pmtiles/pmtiles"
)

type directoryKey struct {
	archive        string
	entityTag      string
	offset, length uint64
	compression    pmtiles.Compression
}

type archiveDirectory struct {
	key       directoryKey
	header    pmtiles.HeaderV3
	entityTag string
	entries   []pmtiles.EntryV3
}

func (directory *archiveDirectory) size() int {
	return 24*len(directory.entries) + len(directory.key.archive) + len(directory.entityTag) + 512
}

type directoryLoad struct {
	done           chan struct{}
	directory      *archiveDirectory
	operationError error
}

type archiveServer struct {
	bucket       pmtiles.Bucket
	publicURL    string
	lifetime     context.Context
	timeout      time.Duration
	maximumLoads int
	capacity     int
	mutex        sync.Mutex
	used         int
	recent       list.List
	cached       map[directoryKey]*list.Element
	pending      map[directoryKey]*directoryLoad
}

var errDirectoryBusy = errors.New("PMTiles directory readers busy")

func newArchiveServer(lifetime context.Context, bucket pmtiles.Bucket, settings configuration) *archiveServer {
	return &archiveServer{
		bucket: bucket, publicURL: settings.publicURL, lifetime: lifetime, timeout: settings.requestTimeout,
		maximumLoads: settings.maxConcurrency, capacity: settings.cacheSizeMB << 20,
		cached: make(map[directoryKey]*list.Element), pending: make(map[directoryKey]*directoryLoad),
	}
}

// Каждый клиент ждёт в пределах своего запроса. Общая операция живёт до собственного
// дедлайна, поэтому отмена первого клиента не лишает остальных результата.
func (server *archiveServer) directory(requestContext context.Context, key directoryKey) (*archiveDirectory, error) {
	if operationError := requestContext.Err(); operationError != nil {
		return nil, operationError
	}
	server.mutex.Lock()
	if element := server.cached[key]; element != nil {
		server.recent.MoveToFront(element)
		directory := element.Value.(*archiveDirectory)
		server.mutex.Unlock()
		return directory, nil
	}
	pending := server.pending[key]
	if pending == nil {
		// Отменённые запросы не должны оставлять неограниченную очередь фоновых чтений.
		if len(server.pending) >= server.maximumLoads {
			server.mutex.Unlock()
			return nil, errDirectoryBusy
		}
		pending = &directoryLoad{done: make(chan struct{})}
		server.pending[key] = pending
		go server.loadDirectory(key, pending)
	}
	server.mutex.Unlock()
	select {
	case <-requestContext.Done():
		return nil, requestContext.Err()
	case <-pending.done:
		return pending.directory, pending.operationError
	}
}

func (server *archiveServer) loadDirectory(key directoryKey, pending *directoryLoad) {
	readingContext, cancel := context.WithTimeout(server.lifetime, server.timeout)
	defer cancel()
	directory, operationError := server.readDirectory(readingContext, key)
	if operationError == nil {
		operationError = readingContext.Err()
	}
	server.mutex.Lock()
	defer server.mutex.Unlock()
	delete(server.pending, key)
	if operationError == nil && directory.size() <= server.capacity {
		for server.used+directory.size() > server.capacity {
			server.removeDirectory(server.recent.Back())
		}
		server.cached[key] = server.recent.PushFront(directory)
		server.used += directory.size()
	}
	pending.directory, pending.operationError = directory, operationError
	close(pending.done)
}

func (server *archiveServer) removeDirectory(element *list.Element) {
	directory := element.Value.(*archiveDirectory)
	server.used -= directory.size()
	delete(server.cached, directory.key)
	server.recent.Remove(element)
}

func (server *archiveServer) forgetRoot(root *archiveDirectory) {
	server.mutex.Lock()
	defer server.mutex.Unlock()
	if element := server.cached[root.key]; element != nil && element.Value == root {
		server.removeDirectory(element)
	}
}

func (server *archiveServer) readDirectory(readingContext context.Context, key directoryKey) (*archiveDirectory, error) {
	length := key.length
	root := length == 0
	if root {
		length = 16384
	}
	if length > maximumDirectoryBytes {
		return nil, errInvalidDirectory
	}
	payload, entityTag, operationError := server.readRange(readingContext, key.archive, key.offset, length, key.entityTag, root)
	if operationError != nil {
		return nil, operationError
	}
	directory := &archiveDirectory{key: key, entityTag: entityTag}
	compression := key.compression
	if root {
		if len(payload) < pmtiles.HeaderV3LenBytes {
			return nil, errInvalidDirectory
		}
		header, headerError := pmtiles.DeserializeHeader(payload)
		if headerError != nil || header.SpecVersion != 3 || header.TileType != pmtiles.Mvt ||
			header.RootOffset < pmtiles.HeaderV3LenBytes || header.RootOffset > uint64(len(payload)) ||
			header.RootLength > uint64(len(payload))-header.RootOffset {
			return nil, errInvalidDirectory
		}
		directory.header = header
		compression = header.InternalCompression
		payload = payload[header.RootOffset : header.RootOffset+header.RootLength]
	}
	directory.entries, operationError = decodeArchiveDirectory(payload, compression)
	return directory, operationError
}
