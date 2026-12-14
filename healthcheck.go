package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const healthcheckTimeout = 3 * time.Second

// isHealthcheckInvocation определяет запуск бинарника в режиме встроенной пробы Docker HEALTHCHECK
// внутри минимального distroless-образа, где отсутствуют shell, curl и wget.
func isHealthcheckInvocation(arguments []string) bool {
	return len(arguments) == 1 && (arguments[0] == "-healthcheck" || arguments[0] == "--healthcheck")
}

func resolveHealthcheckURL(configuredAddress string) (string, error) {
	trimmedAddress := strings.TrimSpace(configuredAddress)
	if trimmedAddress == "" {
		trimmedAddress = defaultHTTPAddress
	}

	host, port, splitError := net.SplitHostPort(trimmedAddress)
	if splitError != nil {
		return "", fmt.Errorf("invalid HTTP_ADDRESS %q: %w", trimmedAddress, splitError)
	}
	if strings.TrimSpace(port) == "" {
		return "", fmt.Errorf("missing port in HTTP_ADDRESS %q", trimmedAddress)
	}

	targetHost := strings.TrimSpace(host)
	if targetHost == "" || targetHost == "0.0.0.0" || targetHost == "::" {
		targetHost = "127.0.0.1"
	}

	return "http://" + net.JoinHostPort(targetHost, port) + "/healthz", nil
}

func runHealthcheck(parentContext context.Context, configuredAddress string) error {
	targetURL, urlError := resolveHealthcheckURL(configuredAddress)
	if urlError != nil {
		return urlError
	}

	requestContext, cancelRequest := context.WithTimeout(parentContext, healthcheckTimeout)
	defer cancelRequest()

	request, requestError := http.NewRequestWithContext(requestContext, http.MethodGet, targetURL, nil)
	if requestError != nil {
		return requestError
	}

	httpClient := &http.Client{Timeout: healthcheckTimeout}
	response, responseError := httpClient.Do(request)
	if responseError != nil {
		return responseError
	}
	defer func() {
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}()

	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("unexpected healthcheck HTTP status %d from %s", response.StatusCode, targetURL)
	}

	return nil
}
