package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/protomaps/go-pmtiles/pmtiles"
	"gocloud.dev/blob"
	_ "gocloud.dev/blob/fileblob"
	"gocloud.dev/gcerrors"
)

var errReleaseNotFound = errors.New("release not found")

type releaseStorage interface {
	Read(context.Context, string, int64) ([]byte, error)
	Verify(context.Context, packageDefinition) (pmtiles.HeaderV3, error)
}

type bucketReleaseStorage struct {
	bucket *blob.Bucket
	local  bool
}

func openReleaseStorage(ctx context.Context, bucketURL string) (*bucketReleaseStorage, error) {
	bucket, err := blob.OpenBucket(ctx, bucketURL)
	if err != nil {
		return nil, err
	}
	return &bucketReleaseStorage{bucket: bucket, local: strings.HasPrefix(bucketURL, "file://")}, nil
}

func (storage *bucketReleaseStorage) Read(ctx context.Context, key string, maximum int64) ([]byte, error) {
	reader, err := storage.bucket.NewReader(ctx, key, nil)
	if gcerrors.Code(err) == gcerrors.NotFound {
		return nil, errReleaseNotFound
	}
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	contents, err := io.ReadAll(io.LimitReader(reader, maximum+1))
	if err != nil {
		return nil, err
	}
	if int64(len(contents)) > maximum {
		return nil, errors.New("storage object exceeds size limit")
	}
	return contents, nil
}

func (storage *bucketReleaseStorage) Verify(ctx context.Context, definition packageDefinition) (pmtiles.HeaderV3, error) {
	archive := definition.Archive
	attributes, err := storage.bucket.Attributes(ctx, archive.Key)
	if err != nil {
		return pmtiles.HeaderV3{}, err
	}
	if attributes.Size != archive.Bytes {
		return pmtiles.HeaderV3{}, errors.New("archive size differs from catalog")
	}
	if storage.local {
		// Local files have no S3 SHA-256 metadata. Verify their actual bytes once,
		// then reuse this verified header across releases with the same reference.
		reader, err := storage.bucket.NewReader(ctx, archive.Key, nil)
		if err != nil {
			return pmtiles.HeaderV3{}, err
		}
		digest := sha256.New()
		// blob.Reader.WriteTo uses a 1 KiB buffer. Read larger blocks when
		// hashing full archives, particularly on mounted serving volumes.
		_, readError := io.CopyBuffer(digest, struct{ io.Reader }{reader}, make([]byte, 1024*1024))
		closeError := reader.Close()
		if readError != nil {
			return pmtiles.HeaderV3{}, readError
		}
		if closeError != nil {
			return pmtiles.HeaderV3{}, closeError
		}
		if hex.EncodeToString(digest.Sum(nil)) != archive.SHA256 {
			return pmtiles.HeaderV3{}, errors.New("local archive checksum differs from catalog")
		}
	} else if attributes.Metadata["sha256"] != archive.SHA256 {
		return pmtiles.HeaderV3{}, errors.New("archive SHA-256 metadata differs from catalog")
	}
	reader, err := storage.bucket.NewRangeReader(ctx, archive.Key, 0, pmtiles.HeaderV3LenBytes, nil)
	if err != nil {
		return pmtiles.HeaderV3{}, err
	}
	defer reader.Close()
	contents, err := io.ReadAll(io.LimitReader(reader, pmtiles.HeaderV3LenBytes+1))
	if err != nil {
		return pmtiles.HeaderV3{}, err
	}
	if len(contents) != pmtiles.HeaderV3LenBytes {
		return pmtiles.HeaderV3{}, errors.New("truncated PMTiles header")
	}
	header, err := pmtiles.DeserializeHeader(contents)
	if err != nil {
		return header, err
	}
	if err := validatePackageHeader(header, definition); err != nil {
		return header, err
	}
	return header, nil
}

func validatePackageHeader(header pmtiles.HeaderV3, definition packageDefinition) error {
	if header.SpecVersion != 3 || header.TileType != pmtiles.Mvt ||
		(header.InternalCompression != pmtiles.Gzip && header.InternalCompression != pmtiles.NoCompression) ||
		(header.TileCompression != pmtiles.Gzip && header.TileCompression != pmtiles.NoCompression) ||
		int(header.MinZoom) < *definition.MinZoom || int(header.MaxZoom) > *definition.MaxZoom || header.MinZoom > header.MaxZoom ||
		header.CenterZoom < header.MinZoom || header.CenterZoom > header.MaxZoom || header.AddressedTilesCount != *definition.TileCount {
		return errors.New("PMTiles format, zoom or tile count differs from catalog")
	}
	actual := []int32{header.MinLonE7, header.MinLatE7, header.MaxLonE7, header.MaxLatE7}
	for index, coordinate := range definition.Bounds {
		if math.Abs(float64(actual[index])-math.Round(coordinate*1e7)) > 1 {
			return errors.New("PMTiles bounds differ from catalog")
		}
	}
	size := uint64(definition.Archive.Bytes)
	for _, section := range [][2]uint64{{header.RootOffset, header.RootLength}, {header.MetadataOffset, header.MetadataLength}, {header.LeafDirectoryOffset, header.LeafDirectoryLength}, {header.TileDataOffset, header.TileDataLength}} {
		if section[0] < 127 || section[0] > size || section[1] > size-section[0] {
			return errors.New("PMTiles section outside archive")
		}
	}
	if header.RootLength == 0 || header.RootOffset+header.RootLength > 16384 || header.MetadataLength == 0 || header.TileDataLength == 0 || header.TileEntriesCount == 0 || header.TileContentsCount == 0 || header.TileEntriesCount > header.AddressedTilesCount || header.TileContentsCount > header.TileEntriesCount {
		return fmt.Errorf("invalid PMTiles directory statistics for %s", definition.Package)
	}
	return nil
}
