package main

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"io"
	"math"

	"github.com/protomaps/go-pmtiles/pmtiles"
)

const maximumDirectoryBytes = 16 << 20

var errInvalidDirectory = errors.New("invalid PMTiles directory")

// В go-pmtiles 1.31.2 DeserializeEntries игнорирует ошибки чтения.
// Только полностью проверенный индекс позволяет отличить пустой тайл от сбоя.
func decodeArchiveDirectory(payload []byte, compression pmtiles.Compression) ([]pmtiles.EntryV3, error) {
	switch compression {
	case pmtiles.Gzip:
		reader, openError := gzip.NewReader(bytes.NewReader(payload))
		if openError != nil {
			return nil, openError
		}
		defer reader.Close()
		decoded, readError := io.ReadAll(io.LimitReader(reader, maximumDirectoryBytes+1))
		if readError != nil {
			return nil, readError
		}
		payload = decoded
	case pmtiles.NoCompression:
	default:
		return nil, errInvalidDirectory
	}
	if len(payload) > maximumDirectoryBytes {
		return nil, errInvalidDirectory
	}
	source := bytes.NewReader(payload)
	count, readError := binary.ReadUvarint(source)
	// На запись приходится не менее четырёх целых чисел, каждое занимает хотя бы байт.
	if readError != nil || count == 0 || count > uint64(source.Len()/4) || count > maximumDirectoryBytes/24 {
		return nil, errInvalidDirectory
	}
	entries := make([]pmtiles.EntryV3, count)
	var identifier uint64
	for index := range entries {
		delta, operationError := binary.ReadUvarint(source)
		if operationError != nil || (index > 0 && delta == 0) || delta > math.MaxInt64-identifier {
			return nil, errInvalidDirectory
		}
		identifier += delta
		entries[index].TileID = identifier
	}
	for index := range entries {
		runLength, operationError := binary.ReadUvarint(source)
		if operationError != nil || runLength > math.MaxUint32 {
			return nil, errInvalidDirectory
		}
		entries[index].RunLength = uint32(runLength)
	}
	for index := range entries {
		length, operationError := binary.ReadUvarint(source)
		if operationError != nil || length == 0 || length > math.MaxUint32 {
			return nil, errInvalidDirectory
		}
		entries[index].Length = uint32(length)
	}
	var end uint64
	for index := range entries {
		encodedOffset, operationError := binary.ReadUvarint(source)
		if operationError != nil || (encodedOffset == 0 && index == 0) {
			return nil, errInvalidDirectory
		}
		offset := end
		if encodedOffset != 0 {
			offset = encodedOffset - 1
		}
		if offset > math.MaxInt64-uint64(entries[index].Length) {
			return nil, errInvalidDirectory
		}
		entries[index].Offset = offset
		end = offset + uint64(entries[index].Length)
	}
	if source.Len() != 0 {
		return nil, errInvalidDirectory
	}
	return entries, nil
}
