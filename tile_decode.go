package main

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"

	"github.com/paulmach/orb/encoding/mvt"
	"github.com/paulmach/protoscan"
)

const (
	maxTilePayloadBytes      = 8 << 20
	maxDecodedTileBytes      = 32 << 20
	maxPooledTileBufferBytes = 1 << 20

	mvtTileLayersField      = 3
	mvtLayerFeaturesField   = 2
	mvtFeatureGeometryField = 4
	mvtCommandMoveTo        = 1
	mvtCommandLineTo        = 2
	mvtCommandClosePath     = 7
)

var errTileTooLarge = errors.New("tile exceeds size limit")

var gzipReaderPool sync.Pool

var decompressedTileBufferPool = sync.Pool{
	New: func() any {
		return new(bytes.Buffer)
	},
}

// tileResponse ограничивает размер копии для внутренних запросов поиска.
// Публичная раздача плиток через PMTiles продолжает работать без этого ограничения.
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

func decodeTileMVT(payload []byte) (layers mvt.Layers, operationError error) {
	return decodeTileMVTWithBudget(payload, nil)
}

func decodeTileMVTWithBudget(payload []byte, budget *nearbyBudget) (layers mvt.Layers, operationError error) {
	// Закреплённый декодер orb паникует на некоторых повреждённых protobuf-сообщениях
	// (например, при отсутствии геометрии у feature). Изолируем сбой на границе хранилища.
	defer func() {
		if recovered := recover(); recovered != nil {
			layers = nil
			operationError = fmt.Errorf("invalid MVT: %v", recovered)
		}
	}()
	if len(payload) > maxTilePayloadBytes {
		return nil, errTileTooLarge
	}
	if budget != nil {
		if reserveError := reserveSearch(&budget.payloadBytes, len(payload), maxSearchPayloadBytes); reserveError != nil {
			return nil, reserveError
		}
	}
	if bytes.HasPrefix(payload, []byte{0x1f, 0x8b}) {
		maximum := maxDecodedTileBytes
		if budget != nil {
			maximum = min(maximum, maxSearchDecodedBytes-budget.decodedBytes)
			if maximum < 0 {
				return nil, errSearchTooLarge
			}
		}
		decompressed, releaseBuffer, decompressError := decompressTilePayload(payload, maximum)
		if decompressError != nil {
			return nil, decompressError
		}
		defer releaseBuffer()
		payload = decompressed
	}
	if budget != nil {
		if reserveError := reserveSearch(&budget.decodedBytes, len(payload), maxSearchDecodedBytes); reserveError != nil {
			return nil, reserveError
		}
	}
	// Проверяем упакованную геометрию до выделения срезов координат в orb:
	// в orb v0.10.0 команда ClosePath для точек обходит проверку границ счётчика.
	if validationError := validateMVTTile(payload, budget); validationError != nil {
		return nil, validationError
	}
	layers, operationError = mvt.Unmarshal(payload)
	if operationError != nil {
		return nil, operationError
	}
	for _, layer := range layers {
		if layer.Extent == 0 {
			return nil, errors.New("MVT layer extent must be positive")
		}
	}
	return layers, nil
}

func decompressTilePayload(payload []byte, maximum int) ([]byte, func(), error) {
	source := bytes.NewReader(payload)
	var reader *gzip.Reader
	if pooled := gzipReaderPool.Get(); pooled != nil {
		reader = pooled.(*gzip.Reader)
		if resetError := reader.Reset(source); resetError != nil {
			gzipReaderPool.Put(reader)
			return nil, nil, resetError
		}
	} else {
		var openError error
		reader, openError = gzip.NewReader(source)
		if openError != nil {
			return nil, nil, openError
		}
	}
	defer func() {
		_ = reader.Close()
		gzipReaderPool.Put(reader)
	}()

	buffer := decompressedTileBufferPool.Get().(*bytes.Buffer)
	buffer.Reset()
	releaseBuffer := func() {
		if buffer.Cap() <= maxPooledTileBufferBytes {
			buffer.Reset()
			decompressedTileBufferPool.Put(buffer)
		}
	}

	estimatedSize := min(max(len(payload)*4, 4096), min(maximum+1, maxPooledTileBufferBytes))
	if estimatedSize > 0 {
		buffer.Grow(estimatedSize)
	}
	if _, readError := buffer.ReadFrom(io.LimitReader(reader, int64(maximum)+1)); readError != nil {
		releaseBuffer()
		return nil, nil, readError
	}
	if buffer.Len() > maximum && maximum < maxDecodedTileBytes {
		releaseBuffer()
		return nil, nil, errSearchTooLarge
	}
	if buffer.Len() > maxDecodedTileBytes {
		releaseBuffer()
		return nil, nil, errTileTooLarge
	}
	if closeError := reader.Close(); closeError != nil {
		releaseBuffer()
		return nil, nil, closeError
	}
	return buffer.Bytes(), releaseBuffer, nil
}

// validateMVTTile сканирует путь Tile.layers -> Layer.features -> Feature.geometry
// с переиспользованием сканеров protoscan без выделения памяти на каждую feature.
func validateMVTTile(payload []byte, budget *nearbyBudget) error {
	tileMessage := protoscan.New(payload)
	layerMessage := protoscan.New(nil)
	featureMessage := protoscan.New(nil)
	var geometryCommands *protoscan.Iterator

	for tileMessage.Next() {
		if tileMessage.FieldNumber() != mvtTileLayersField {
			tileMessage.Skip()
			continue
		}
		layerData, layerDataError := tileMessage.MessageData()
		if layerDataError != nil {
			return layerDataError
		}
		layerMessage.Reset(layerData)
		for layerMessage.Next() {
			if layerMessage.FieldNumber() != mvtLayerFeaturesField {
				layerMessage.Skip()
				continue
			}
			if budget != nil {
				if reserveError := reserveSearch(&budget.features, 1, maxSearchFeatures); reserveError != nil {
					return reserveError
				}
			}
			featureData, featureDataError := layerMessage.MessageData()
			if featureDataError != nil {
				return featureDataError
			}
			featureMessage.Reset(featureData)
			foundGeometry := false
			for featureMessage.Next() {
				if featureMessage.FieldNumber() != mvtFeatureGeometryField {
					featureMessage.Skip()
					continue
				}
				foundGeometry = true
				var iteratorError error
				geometryCommands, iteratorError = featureMessage.Iterator(geometryCommands)
				if iteratorError != nil {
					return iteratorError
				}
				if !geometryCommands.HasNext() {
					return errors.New("empty MVT geometry")
				}
				for geometryCommands.HasNext() {
					commandValue, readError := geometryCommands.Uint32()
					if readError != nil {
						return readError
					}
					command, count := commandValue&7, commandValue>>3
					if count == 0 || (command != mvtCommandMoveTo && command != mvtCommandLineTo && command != mvtCommandClosePath) {
						return errors.New("invalid MVT geometry command")
					}
					if command == mvtCommandClosePath {
						if count != 1 {
							return errors.New("invalid MVT ClosePath count")
						}
						continue
					}
					if budget != nil {
						if reserveError := reserveSearch(&budget.vertices, int(count), maxSearchVertices); reserveError != nil {
							return reserveError
						}
					}
					// Вычитываем все параметры команды, чтобы отсечь обрезанный поток до аллокаций.
					for parameterIndex := uint32(0); parameterIndex < 2*count; parameterIndex++ {
						if _, readError := geometryCommands.Uint32(); readError != nil {
							return readError
						}
					}
				}
			}
			if featureError := featureMessage.Err(); featureError != nil {
				return featureError
			}
			if !foundGeometry {
				return errors.New("missing MVT geometry")
			}
		}
		if layerError := layerMessage.Err(); layerError != nil {
			return layerError
		}
	}
	return tileMessage.Err()
}
