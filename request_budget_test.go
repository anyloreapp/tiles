package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type waitingTileServer struct {
	entered   chan struct{}
	released  chan struct{}
	cancelled chan struct{}
}

func (server *waitingTileServer) ServeHTTP(writer http.ResponseWriter, request *http.Request) int {
	server.entered <- struct{}{}
	<-request.Context().Done()
	server.cancelled <- struct{}{}
	// Намеренно медленно завершает отмену: слот обязан оставаться занят.
	<-server.released
	return http.StatusServiceUnavailable
}

func TestReadTimeoutRetainsSlotAndHealthRemainsAvailable(t *testing.T) {
	server := &waitingTileServer{
		entered: make(chan struct{}, 2), released: make(chan struct{}), cancelled: make(chan struct{}, 2),
	}
	defer close(server.released)
	handler := newBoundedHandler(server, []string{"siberia"}, nil, regionCatalog{}, 30*time.Millisecond, 1)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/tiles/siberia", nil))
		done <- response
	}()
	<-server.entered
	select {
	case response := <-done:
		if response.Code != http.StatusServiceUnavailable {
			t.Fatalf("expired request status=%d", response.Code)
		}
	case <-time.After(time.Second):
		t.Fatal("tile read ignored its request budget")
	}
	<-server.cancelled
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/tiles/siberia", nil))
	if response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") != "1" {
		t.Fatalf("occupied slot accepted another read: status=%d", response.Code)
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("tile reads blocked health: status=%d", response.Code)
	}
	select {
	case <-server.entered:
		t.Fatal("second storage read escaped the concurrency limit")
	default:
	}
}
