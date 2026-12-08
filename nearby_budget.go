package main

import "errors"

// Лимиты относятся ко всему поиску, включая фрагменты из разных регионов.
const maxSearchPayloadBytes = 16 << 20
const maxSearchDecodedBytes = 32 << 20
const maxSearchFeatures = 20000
const maxSearchVertices = 500000
const maxSearchObjects = 5000
const maxSearchResponseBytes = 4 << 20

var errSearchTooLarge = errors.New("search exceeds object or geometry budget; reduce radius")

type nearbyBudget struct {
	payloadBytes int
	decodedBytes int
	features     int
	vertices     int
	objects      int
}

func reserveSearch(counter *int, amount, maximum int) error {
	if amount < 0 || amount > maximum-*counter {
		return errSearchTooLarge
	}
	*counter += amount
	return nil
}
