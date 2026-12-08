package main

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// runHTTPServer ожидает завершения запросов: закрытие listener ещё не завершает Shutdown.
func runHTTPServer(requestContext context.Context, server *http.Server, serve func() error) error {
	finished := make(chan error, 1)
	go func() { finished <- serve() }()
	select {
	case operationError := <-finished:
		return operationError
	case <-requestContext.Done():
	}
	shutdownContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	shutdownError := server.Shutdown(shutdownContext)
	if shutdownError != nil {
		// По истечении срока принудительно закрываем соединения и освобождаем listener.
		shutdownError = errors.Join(shutdownError, server.Close())
	}
	serveError := <-finished
	if errors.Is(serveError, http.ErrServerClosed) {
		serveError = nil
	}
	return errors.Join(shutdownError, serveError)
}
