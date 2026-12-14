package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestIsHealthcheckInvocation(testingSuite *testing.T) {
	if !isHealthcheckInvocation([]string{"-healthcheck"}) {
		testingSuite.Fatal("expected -healthcheck to be recognized")
	}
	if !isHealthcheckInvocation([]string{"--healthcheck"}) {
		testingSuite.Fatal("expected --healthcheck to be recognized")
	}
	if isHealthcheckInvocation(nil) || isHealthcheckInvocation([]string{"-healthcheck", "extra"}) {
		testingSuite.Fatal("unexpected healthcheck match for invalid arguments")
	}
}

func TestResolveHealthcheckURL(testingSuite *testing.T) {
	cases := []struct {
		address  string
		expected string
	}{
		{address: "", expected: "http://127.0.0.1:8000/healthz"},
		{address: ":8080", expected: "http://127.0.0.1:8080/healthz"},
		{address: "0.0.0.0:8000", expected: "http://127.0.0.1:8000/healthz"},
		{address: "[::]:9000", expected: "http://127.0.0.1:9000/healthz"},
		{address: "127.0.0.1:8123", expected: "http://127.0.0.1:8123/healthz"},
	}

	for _, testCase := range cases {
		actualURL, resolveError := resolveHealthcheckURL(testCase.address)
		if resolveError != nil {
			testingSuite.Fatalf("resolveHealthcheckURL(%q) unexpected error: %v", testCase.address, resolveError)
		}
		if actualURL != testCase.expected {
			testingSuite.Fatalf("resolveHealthcheckURL(%q) = %q, want %q", testCase.address, actualURL, testCase.expected)
		}
	}
}

func TestRunHealthcheckAgainstLocalServer(testingSuite *testing.T) {
	healthyServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/healthz" {
			http.NotFound(writer, request)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer healthyServer.Close()

	parsedServerURL, parseError := url.Parse(healthyServer.URL)
	if parseError != nil {
		testingSuite.Fatalf("parse test server URL: %v", parseError)
	}

	if checkError := runHealthcheck(context.Background(), parsedServerURL.Host); checkError != nil {
		testingSuite.Fatalf("expected healthy check to succeed, got: %v", checkError)
	}

	failingServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "unhealthy", http.StatusServiceUnavailable)
	}))
	defer failingServer.Close()

	parsedFailingURL, parseFailingError := url.Parse(failingServer.URL)
	if parseFailingError != nil {
		testingSuite.Fatalf("parse failing server URL: %v", parseFailingError)
	}

	if checkError := runHealthcheck(context.Background(), parsedFailingURL.Host); checkError == nil {
		testingSuite.Fatal("expected unhealthy status to return an error")
	}
}
