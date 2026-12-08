package main

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/paulmach/orb/encoding/mvt"
	"github.com/paulmach/protoscan"
)

const maxTilePayloadBytes = 8 << 20
const maxDecodedTileBytes = 32 << 20

var errTileTooLarge = errors.New("tile exceeds size limit")

// tileResponse bounds the copy made for internal nearby requests. Public tile
// responses still stream through the PMTiles handler without this restriction.
type tileResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
	err    error
}

func (response *tileResponse) Header() http.Header { return response.header }

func (response *tileResponse) WriteHeader(status int) {
	if response.status == 0 {
		response.status = status
	}
}

func (response *tileResponse) Write(payload []byte) (int, error) {
	response.WriteHeader(http.StatusOK)
	if response.err != nil {
		return 0, response.err
	}
	if len(payload) > maxTilePayloadBytes-response.body.Len() {
		response.err = errTileTooLarge
		return 0, response.err
	}
	return response.body.Write(payload)
}

func decodeTileMVT(payload []byte) (layers mvt.Layers, err error) {
	return decodeTileMVTWithBudget(payload, nil)
}

func decodeTileMVTWithBudget(payload []byte, budget *nearbyBudget) (layers mvt.Layers, err error) {
	// The pinned orb decoder panics for some malformed protobufs (for example,
	// a feature without geometry). Keep that failure at the storage boundary.
	defer func() {
		if recovered := recover(); recovered != nil {
			layers = nil
			err = fmt.Errorf("invalid MVT: %v", recovered)
		}
	}()
	if len(payload) > maxTilePayloadBytes {
		return nil, errTileTooLarge
	}
	if budget != nil {
		if err := reserveSearch(&budget.payloadBytes, len(payload), maxSearchPayloadBytes); err != nil {
			return nil, err
		}
	}
	if bytes.HasPrefix(payload, []byte{0x1f, 0x8b}) {
		reader, err := gzip.NewReader(bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		defer reader.Close()
		maximum := maxDecodedTileBytes
		if budget != nil {
			maximum = min(maximum, maxSearchDecodedBytes-budget.decodedBytes)
		}
		payload, err = io.ReadAll(io.LimitReader(reader, int64(maximum)+1))
		if err != nil {
			return nil, err
		}
		if len(payload) > maximum && maximum < maxDecodedTileBytes {
			return nil, errSearchTooLarge
		}
		if len(payload) > maxDecodedTileBytes {
			return nil, errTileTooLarge
		}
	}
	if budget != nil {
		if err := reserveSearch(&budget.decodedBytes, len(payload), maxSearchDecodedBytes); err != nil {
			return nil, err
		}
	}
	// Inspect packed geometry before orb allocates coordinate slices. In orb
	// v0.10.0 a ClosePath used as a point command bypasses its count bounds check.
	if err := validateMVTGeometry(payload, []int{3, 2, 4}, budget); err != nil {
		return nil, err
	}
	layers, err = mvt.Unmarshal(payload)
	if err != nil {
		return nil, err
	}
	for _, layer := range layers {
		if layer.Extent == 0 {
			return nil, errors.New("MVT layer extent must be positive")
		}
	}
	return layers, nil
}

// The protobuf field path is Tile.layers -> Layer.features -> Feature.geometry.
// Scan without constructing a second in-memory copy of the decoded tile.
func validateMVTGeometry(payload []byte, fieldPath []int, budget *nearbyBudget) error {
	message := protoscan.New(payload)
	found := false
	for message.Next() {
		if message.FieldNumber() != fieldPath[0] {
			message.Skip()
			continue
		}
		found = true
		if len(fieldPath) > 1 {
			if len(fieldPath) == 2 && budget != nil {
				if err := reserveSearch(&budget.features, 1, maxSearchFeatures); err != nil {
					return err
				}
			}
			child, err := message.MessageData()
			if err != nil {
				return err
			}
			if err := validateMVTGeometry(child, fieldPath[1:], budget); err != nil {
				return err
			}
			continue
		}
		commands, err := message.Iterator(nil)
		if err != nil {
			return err
		}
		if !commands.HasNext() {
			return errors.New("empty MVT geometry")
		}
		for commands.HasNext() {
			value, err := commands.Uint32()
			if err != nil {
				return err
			}
			command, count := value&7, value>>3
			if count == 0 || (command != 1 && command != 2 && command != 7) {
				return errors.New("invalid MVT geometry command")
			}
			if command == 7 {
				if count != 1 {
					return errors.New("invalid MVT ClosePath count")
				}
				continue
			}
			if budget != nil {
				if err := reserveSearch(&budget.vertices, int(count), maxSearchVertices); err != nil {
					return err
				}
			}
			// Reading validates truncated streams before any coordinate allocation.
			for index := uint32(0); index < 2*count; index++ {
				if _, err := commands.Uint32(); err != nil {
					return err
				}
			}
		}
	}
	if err := message.Err(); err != nil {
		return err
	}
	if len(fieldPath) == 1 && !found {
		return errors.New("missing MVT geometry")
	}
	return nil
}
