package main

import (
	"bytes"
	"compress/gzip"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/paulmach/orb/encoding/mvt/vectortile"
	"github.com/paulmach/orb/maptile"
)

func TestDecodeTileRejectsUnsafeGeometryAndZeroExtent(t *testing.T) {
	for _, test := range []struct {
		name     string
		geometry []uint32
		extent   uint32
	}{
		{"missing geometry", nil, 4096},
		{"invalid point count", []uint32{(1000 << 3) | 7, 0, 0}, 4096},
		{"truncated coordinates", []uint32{(1000 << 3) | 1, 0, 0}, 4096},
		{"zero extent", []uint32{9, 0, 0}, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			name, version := "poi", uint32(2)
			kind := vectortile.Tile_POINT
			tile := vectortile.Tile{Layers: []*vectortile.Tile_Layer{{
				Name: &name, Version: &version, Extent: &test.extent,
				Features: []*vectortile.Tile_Feature{{Type: &kind, Geometry: test.geometry}},
			}}}
			payload, err := tile.Marshal()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := decodeTileMVT(payload); err == nil {
				t.Fatal("invalid tile was accepted")
			}
		})
	}
}

func TestDecodeTileLimitsGzipExpansion(t *testing.T) {
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	chunk := make([]byte, 1<<20)
	for index := 0; index < maxDecodedTileBytes/len(chunk)+1; index++ {
		if _, err := writer.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := decodeTileMVT(compressed.Bytes()); !errors.Is(err, errTileTooLarge) {
		t.Fatalf("gzip expansion was not limited: %v", err)
	}
}

func TestReadTileLimitsPayloadAcrossWrites(t *testing.T) {
	server := tileHandlerFunc(func(writer http.ResponseWriter, request *http.Request) int {
		chunk := make([]byte, 1<<20)
		for index := 0; index <= maxTilePayloadBytes/len(chunk); index++ {
			_, _ = writer.Write(chunk)
		}
		return http.StatusOK
	})
	request := httptest.NewRequest(http.MethodGet, nearbyTestURL, nil)
	if _, _, err := readTile(request, server, "test", maptile.New(0, 0, 0)); !errors.Is(err, errTileTooLarge) {
		t.Fatalf("tile payload was not limited: %v", err)
	}
}

func FuzzDecodeTileMVT(f *testing.F) {
	f.Add([]byte{0x1f})
	f.Add([]byte{0x1f, 0x8b})
	f.Add([]byte{0x1a, 0x10, 0x0a, 0x03, 'p', 'o', 'i', 0x12, 0x04, 0x08, 0x01, 0x18, 0x01, 0x28, 0x80, 0x20, 0x78, 0x02})
	f.Fuzz(func(t *testing.T, payload []byte) {
		_, _ = decodeTileMVT(payload)
	})
}
