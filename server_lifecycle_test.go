package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// TestShutdownWaitsForActiveRequest проверяет ответ после закрытия listener.
func TestShutdownWaitsForActiveRequest(testCase *testing.T) {
	listener, operationError := net.Listen("tcp", "127.0.0.1:0")
	if operationError != nil {
		testCase.Fatal(operationError)
	}
	defer listener.Close()
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	server := &http.Server{Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		close(started)
		<-release
		_, _ = writer.Write([]byte("completed"))
	}), ReadHeaderTimeout: time.Second}
	requestContext, cancel := context.WithCancel(testCase.Context())
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		finished <- runHTTPServer(requestContext, server, func() error { return server.Serve(listener) })
	}()
	responseFinished := make(chan error, 1)
	go func() {
		client := &http.Client{Timeout: 3 * time.Second}
		response, failure := client.Get("http://" + listener.Addr().String())
		if failure == nil {
			defer response.Body.Close()
			var body []byte
			body, failure = io.ReadAll(response.Body)
			if failure == nil && string(body) != "completed" {
				failure = io.ErrUnexpectedEOF
			}
		}
		responseFinished <- failure
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		testCase.Fatal("request did not start")
	}
	cancel()
	select {
	case failure := <-finished:
		testCase.Fatalf("shutdown finished before active response: %v", failure)
	case <-time.After(50 * time.Millisecond):
	}
	release <- struct{}{}
	for _, completion := range []chan error{responseFinished, finished} {
		select {
		case failure := <-completion:
			if failure != nil {
				testCase.Fatal(failure)
			}
		case <-time.After(3 * time.Second):
			testCase.Fatal("shutdown or request did not finish")
		}
	}
}
