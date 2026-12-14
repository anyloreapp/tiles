package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/protomaps/go-pmtiles/pmtiles"
)

var errZoomOutsideArchive = errors.New("zoom outside archive")

func (server *archiveServer) readRange(readingContext context.Context, archive string, offset, length uint64, entityTag string, allowShort bool) ([]byte, string, error) {
	if length == 0 || length > math.MaxInt64 || offset > math.MaxInt64-length {
		return nil, "", errInvalidDirectory
	}
	reader, receivedTag, _, operationError := server.bucket.NewRangeReaderEtag(readingContext, archive+".pmtiles", int64(offset), int64(length), entityTag)
	if operationError != nil {
		return nil, "", operationError
	}
	defer reader.Close()
	payload, operationError := io.ReadAll(io.LimitReader(reader, int64(length)))
	if operationError != nil {
		return nil, "", operationError
	}
	if operationError := readingContext.Err(); operationError != nil {
		return nil, "", operationError
	}
	if !allowShort && uint64(len(payload)) != length {
		return nil, "", io.ErrUnexpectedEOF
	}
	return payload, receivedTag, nil
}

func (server *archiveServer) tile(requestContext context.Context, root *archiveDirectory, zoom uint8, column, row uint32) ([]byte, error) {
	header := root.header
	if zoom < header.MinZoom || zoom > header.MaxZoom {
		return nil, errZoomOutsideArchive
	}
	identifier := pmtiles.ZxyToID(zoom, column, row)
	directory := root
	for depth := 0; depth < 4; depth++ {
		entry, found := pmtiles.FindTile(directory.entries, identifier)
		if !found {
			return nil, nil
		}
		start, size := header.TileDataOffset, header.TileDataLength
		if entry.RunLength == 0 {
			start, size = header.LeafDirectoryOffset, header.LeafDirectoryLength
		}
		length := uint64(entry.Length)
		if entry.Offset > size || length > size-entry.Offset || start > math.MaxInt64-entry.Offset {
			return nil, errInvalidDirectory
		}
		offset := start + entry.Offset
		if entry.RunLength != 0 {
			payload, _, operationError := server.readRange(requestContext, root.key.archive, offset, length, root.entityTag, false)
			return payload, operationError
		}
		var operationError error
		directory, operationError = server.directory(requestContext, directoryKey{
			archive: root.key.archive, entityTag: root.entityTag, offset: offset, length: length, compression: header.InternalCompression,
		})
		if operationError != nil {
			return nil, operationError
		}
	}
	return nil, errInvalidDirectory
}

func (server *archiveServer) metadata(requestContext context.Context, root *archiveDirectory) ([]byte, error) {
	header := root.header
	payload, _, operationError := server.readRange(requestContext, root.key.archive, header.MetadataOffset, header.MetadataLength, root.entityTag, false)
	if operationError != nil {
		return nil, operationError
	}
	metadata, operationError := pmtiles.DeserializeMetadataBytes(bytes.NewReader(payload), header.InternalCompression)
	if operationError != nil {
		return nil, operationError
	}
	return pmtiles.CreateTileJSON(header, metadata, server.publicURL+"/"+root.key.archive)
}

// Здесь поступают только канонические пути после проверки маршрута и владельца пакета.
func (server *archiveServer) Get(requestContext context.Context, path string) (int, map[string]string, []byte) {
	name := strings.TrimPrefix(path, "/")
	archive, metadata := strings.CutSuffix(name, ".json")
	var zoom uint8
	var column, row uint32
	if !metadata {
		coordinates := strings.Split(strings.TrimSuffix(name, ".mvt"), "/")
		position := len(coordinates) - 3
		if position < 1 {
			return http.StatusNotFound, nil, nil
		}
		archive = strings.Join(coordinates[:position], "/")
		var valid bool
		zoom, column, row, valid = parseTileCoordinates(coordinates[position], coordinates[position+1], coordinates[position+2], maxArchiveTileZoom)
		if !valid {
			return http.StatusNotFound, nil, nil
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		root, operationError := server.directory(requestContext, directoryKey{archive: archive})
		var payload []byte
		if operationError == nil {
			if metadata {
				payload, operationError = server.metadata(requestContext, root)
			} else {
				payload, operationError = server.tile(requestContext, root, zoom, column, row)
			}
		}
		if operationError != nil {
			var refresh *pmtiles.RefreshRequiredError
			if root != nil && errors.As(operationError, &refresh) {
				server.forgetRoot(root)
				continue
			}
			if errors.Is(operationError, errZoomOutsideArchive) {
				return http.StatusNotFound, nil, nil
			}
			if requestContext.Err() != nil || errors.Is(operationError, errDirectoryBusy) || errors.Is(operationError, context.DeadlineExceeded) {
				return http.StatusServiceUnavailable, nil, nil
			}
			return http.StatusBadGateway, nil, nil
		}
		if payload == nil {
			return http.StatusNoContent, nil, nil
		}
		digest := sha256.Sum256(payload)
		headers := map[string]string{"ETag": `"` + hex.EncodeToString(digest[:]) + `"`, "Content-Type": "application/x-protobuf"}
		if metadata {
			headers["Content-Type"] = "application/json"
		} else {
			switch root.header.TileCompression {
			case pmtiles.Gzip:
				headers["Content-Encoding"] = "gzip"
			case pmtiles.Brotli:
				headers["Content-Encoding"] = "br"
			case pmtiles.Zstd:
				headers["Content-Encoding"] = "zstd"
			}
		}
		return http.StatusOK, headers, payload
	}
	return http.StatusBadGateway, nil, nil
}

func (server *archiveServer) ServeHTTP(writer http.ResponseWriter, request *http.Request) int {
	status, headers, payload := server.Get(request.Context(), request.URL.Path)
	if status != http.StatusOK {
		if status >= 500 {
			writer.Header().Set("Cache-Control", "no-store")
		}
		writer.WriteHeader(status)
		return status
	}
	for name, value := range headers {
		writer.Header().Set(name, value)
	}
	http.ServeContent(writer, request, "", time.Time{}, bytes.NewReader(payload))
	return status
}
