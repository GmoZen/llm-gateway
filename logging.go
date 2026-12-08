package main

import (
	"log"
	"net/http"
	"time"
)

// logRequests is the outermost handler. It creates the requestInfo that later
// handlers fill in, and logs one line per request once everything is done.
func logRequests(nextHandler http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		start := time.Now()

		info := &requestInfo{}
		request = request.WithContext(withRequestInfo(request.Context(), info))

		rec := &statusRecorder{ResponseWriter: writer, status: http.StatusOK}
		nextHandler.ServeHTTP(rec, request)

		log.Printf("%s %s -> %d (%s) %s",
			request.Method, request.URL.Path, rec.status,
			time.Since(start).Round(time.Millisecond), info)
	})
}

// statusRecorder captures the status code the proxy writes, so we can log it.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// Unwrap lets the proxy reach the original ResponseWriter, e.g. to flush
// streamed responses immediately.
func (s *statusRecorder) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}
