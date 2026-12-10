package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"sync"

	"github.com/protomaps/go-pmtiles/pmtiles"
	"gocloud.dev/blob"
	_ "gocloud.dev/blob/fileblob"
	"gocloud.dev/gcerrors"
)

const archiveHashBufferBytes = 1 << 20

var errReleaseNotFound = errors.New("release not found")

var archiveHashBufferPool = sync.Pool{
	New: func() any {
		buffer := make([]byte, archiveHashBufferBytes)
		return &buffer
	},
}

type releaseStorage interface {
	Read(context.Context, string, int64) ([]byte, error)
	Verify(context.Context, packageDefinition) (pmtiles.HeaderV3, error)
}

type bucketReleaseStorage struct {
	bucket *blob.Bucket
	local  bool
}

func openReleaseStorage(requestContext context.Context, bucketURL string) (*bucketReleaseStorage, error) {
	bucket, operationError := blob.OpenBucket(requestContext, bucketURL)
	if operationError != nil {
		return nil, operationError
	}
	parsedURL, parseError := url.Parse(bucketURL)
	local := parseError == nil && parsedURL.Scheme == "file"
	return &bucketReleaseStorage{bucket: bucket, local: local}, nil
}

func (storage *bucketReleaseStorage) Read(requestContext context.Context, key string, maximum int64) ([]byte, error) {
	reader, operationError := storage.bucket.NewReader(requestContext, key, nil)
	if gcerrors.Code(operationError) == gcerrors.NotFound {
		return nil, errReleaseNotFound
	}
	if operationError != nil {
		return nil, operationError
	}
	defer reader.Close()
	contents, operationError := io.ReadAll(io.LimitReader(reader, maximum+1))
	if operationError != nil {
		return nil, operationError
	}
	if int64(len(contents)) > maximum {
		return nil, errors.New("storage object exceeds size limit")
	}
	return contents, nil
}

func (storage *bucketReleaseStorage) Verify(requestContext context.Context, definition packageDefinition) (pmtiles.HeaderV3, error) {
	archive := definition.Archive
	if archive == nil {
		return pmtiles.HeaderV3{}, errors.New("missing archive reference")
	}
	attributes, operationError := storage.bucket.Attributes(requestContext, archive.Key)
	if operationError != nil {
		return pmtiles.HeaderV3{}, operationError
	}
	if attributes.Size != archive.Bytes {
		return pmtiles.HeaderV3{}, errors.New("archive size differs from catalog")
	}

	var headerBytes [pmtiles.HeaderV3LenBytes]byte
	if storage.local {
		// У локальных файлов нет S3-метаданных SHA-256: читаем файл один раз,
		// одновременно снимая заголовок и полный хеш без повторного открытия и TOCTOU.
		if operationError := storage.hashLocalArchiveAndReadHeader(requestContext, archive, headerBytes[:]); operationError != nil {
			return pmtiles.HeaderV3{}, operationError
		}
	} else {
		if attributes.Metadata["sha256"] != archive.SHA256 {
			return pmtiles.HeaderV3{}, errors.New("archive SHA-256 metadata differs from catalog")
		}
		if operationError := storage.readHeaderRange(requestContext, archive.Key, headerBytes[:]); operationError != nil {
			return pmtiles.HeaderV3{}, operationError
		}
	}

	header, operationError := pmtiles.DeserializeHeader(headerBytes[:])
	if operationError != nil {
		return header, operationError
	}
	if operationError := validatePackageHeader(header, definition); operationError != nil {
		return header, operationError
	}
	return header, nil
}

func (storage *bucketReleaseStorage) hashLocalArchiveAndReadHeader(requestContext context.Context, archive *packageArchive, headerBytes []byte) error {
	reader, operationError := storage.bucket.NewReader(requestContext, archive.Key, nil)
	if operationError != nil {
		return operationError
	}
	if _, readError := io.ReadFull(reader, headerBytes); readError != nil {
		_ = reader.Close()
		if errors.Is(readError, io.EOF) || errors.Is(readError, io.ErrUnexpectedEOF) {
			return errors.New("truncated PMTiles header")
		}
		return readError
	}
	digest := sha256.New()
	_, _ = digest.Write(headerBytes)

	bufferPointer := archiveHashBufferPool.Get().(*[]byte)
	// blob.Reader.WriteTo использует буфер 1 КиБ; скрываем его через struct{io.Reader},
	// чтобы хешировать архивы крупными блоками из пула.
	copiedBytes, readError := io.CopyBuffer(digest, struct{ io.Reader }{reader}, *bufferPointer)
	archiveHashBufferPool.Put(bufferPointer)
	closeError := reader.Close()
	if readError != nil {
		return readError
	}
	if closeError != nil {
		return closeError
	}
	if int64(len(headerBytes))+copiedBytes != archive.Bytes {
		return errors.New("archive size changed during verification")
	}
	if hex.EncodeToString(digest.Sum(nil)) != archive.SHA256 {
		return errors.New("local archive checksum differs from catalog")
	}
	return nil
}

func (storage *bucketReleaseStorage) readHeaderRange(requestContext context.Context, key string, headerBytes []byte) error {
	reader, operationError := storage.bucket.NewRangeReader(requestContext, key, 0, int64(len(headerBytes)), nil)
	if operationError != nil {
		return operationError
	}
	defer reader.Close()
	if _, readError := io.ReadFull(reader, headerBytes); readError != nil {
		if errors.Is(readError, io.EOF) || errors.Is(readError, io.ErrUnexpectedEOF) {
			return errors.New("truncated PMTiles header")
		}
		return readError
	}
	return nil
}

func validatePackageHeader(header pmtiles.HeaderV3, definition packageDefinition) error {
	if definition.Archive == nil || definition.MinZoom == nil || definition.MaxZoom == nil || definition.TileCount == nil {
		return errors.New("incomplete package definition")
	}
	if header.SpecVersion != 3 || header.TileType != pmtiles.Mvt ||
		(header.InternalCompression != pmtiles.Gzip && header.InternalCompression != pmtiles.NoCompression) ||
		(header.TileCompression != pmtiles.Gzip && header.TileCompression != pmtiles.NoCompression) ||
		int(header.MinZoom) < *definition.MinZoom || int(header.MaxZoom) > *definition.MaxZoom || header.MinZoom > header.MaxZoom ||
		header.CenterZoom < header.MinZoom || header.CenterZoom > header.MaxZoom || header.AddressedTilesCount != *definition.TileCount {
		return errors.New("PMTiles format, zoom or tile count differs from catalog")
	}
	actual := [4]int32{header.MinLonE7, header.MinLatE7, header.MaxLonE7, header.MaxLatE7}
	for index, coordinate := range definition.Bounds {
		if math.Abs(float64(actual[index])-math.Round(coordinate*1e7)) > 1 {
			return errors.New("PMTiles bounds differ from catalog")
		}
	}
	size := uint64(definition.Archive.Bytes)
	sections := [4]struct {
		offset     uint64
		length     uint64
		allowEmpty bool
	}{
		{offset: header.RootOffset, length: header.RootLength},
		{offset: header.MetadataOffset, length: header.MetadataLength},
		// По спецификации PMTiles v3 архив без листовых директорий может иметь LeafDirectoryOffset == 0.
		{offset: header.LeafDirectoryOffset, length: header.LeafDirectoryLength, allowEmpty: true},
		{offset: header.TileDataOffset, length: header.TileDataLength},
	}
	for _, section := range sections {
		if section.allowEmpty && section.length == 0 && section.offset == 0 {
			continue
		}
		if section.offset < pmtiles.HeaderV3LenBytes || section.offset > size || section.length > size-section.offset {
			return errors.New("PMTiles section outside archive")
		}
	}
	if header.RootLength == 0 || header.RootOffset+header.RootLength > 16384 || header.MetadataLength == 0 || header.TileDataLength == 0 ||
		header.TileEntriesCount == 0 || header.TileContentsCount == 0 ||
		header.TileEntriesCount > header.AddressedTilesCount || header.TileContentsCount > header.TileEntriesCount {
		return fmt.Errorf("invalid PMTiles directory statistics for %s", definition.Package)
	}
	return nil
}
