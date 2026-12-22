package clienterror

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"syscall"
)

// RequestBodyError is a failure to read an inbound request body, with the status
// that describes it. Its message never contains body content.
type RequestBodyError struct {
	Status int
	Read   int
	Length int64
	Cause  error
}

func (e *RequestBodyError) Error() string {
	return fmt.Sprintf("request body read stopped after %d bytes (Content-Length %d): %v", e.Read, e.Length, e.Cause)
}

func (e *RequestBodyError) Unwrap() error   { return e.Cause }
func (e *RequestBodyError) StatusCode() int { return e.Status }

// NewRequestBodyError classifies a failed body read: 499 when the client went
// away, 408 when it was too slow, 500 when the server closed the body itself, and
// 400 for the remaining errors, which net/http raises for malformed framing. The
// size-limit error is returned unchanged because callers report it on its own.
func NewRequestBodyError(cause error, read int, length int64) error {
	var maxBytes *http.MaxBytesError
	if cause == nil || errors.As(cause, &maxBytes) {
		return cause
	}
	status := http.StatusBadRequest
	var timeout interface{ Timeout() bool }
	var network *net.OpError
	switch {
	case errors.As(cause, &timeout) && timeout.Timeout():
		status = http.StatusRequestTimeout
	case errors.Is(cause, http.ErrBodyReadAfterClose):
		status = http.StatusInternalServerError
	case errors.Is(cause, context.Canceled), errors.Is(cause, io.ErrUnexpectedEOF), errors.Is(cause, net.ErrClosed),
		errors.Is(cause, syscall.ECONNRESET), errors.Is(cause, syscall.EPIPE), errors.As(cause, &network),
		// HTTP/2 reports a dropped connection only through this text.
		cause.Error() == "client disconnected":
		status = StatusClientClosedRequest
	}
	return &RequestBodyError{Status: status, Read: read, Length: length, Cause: cause}
}
