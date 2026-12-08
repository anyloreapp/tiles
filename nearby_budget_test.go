package main

import (
	"errors"
	"github.com/paulmach/orb"
	"github.com/paulmach/orb/encoding/mvt"
	"github.com/paulmach/orb/geojson"
	"strings"
	"testing"
)

func TestNearbyBudgetAccumulatesAcrossTiles(testCase *testing.T) {
	feature := geojson.NewFeature(orb.Point{12, 15})
	feature.ID = 1
	payload, err := mvt.Marshal(mvt.NewLayers(map[string]*geojson.FeatureCollection{"poi": {Features: []*geojson.Feature{feature}}}))
	if err != nil {
		testCase.Fatal(err)
	}
	budget := &nearbyBudget{payloadBytes: maxSearchPayloadBytes - len(payload)}
	if _, err := decodeTileMVTWithBudget(payload, budget); err != nil {
		testCase.Fatal(err)
	}
	if _, err := decodeTileMVTWithBudget(payload, budget); !errors.Is(err, errSearchTooLarge) {
		testCase.Fatalf("next tile escaped shared byte budget: %v", err)
	}
	for _, budget := range []*nearbyBudget{
		{features: maxSearchFeatures},
		{vertices: maxSearchVertices},
		{decodedBytes: maxSearchDecodedBytes},
	} {
		if _, err := decodeTileMVTWithBudget(payload, budget); !errors.Is(err, errSearchTooLarge) {
			testCase.Fatalf("tile escaped geometry/decoded budget: %v", err)
		}
	}
}

func TestNearbyOutputBudgetCountsSharedDictionaryOccurrences(testCase *testing.T) {
	feature := geojson.NewFeature(orb.Point{12, 15})
	feature.Properties["shared"] = strings.Repeat("x", 600000)
	result := nearbyResponse{}
	for index := 0; index < 8; index++ {
		result.Objects = append(result.Objects, nearbyObject{SourceKey: "osm:node:1", Feature: feature})
	}
	if nearbyResponseFits(result) {
		testCase.Fatal("shared dictionary text escaped output budget")
	}
	result.Objects = result.Objects[:1]
	if !nearbyResponseFits(result) {
		testCase.Fatal("ordinary bounded output was rejected")
	}
}
