package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// MonarchProvider lazily resolves a Monarch client on demand so Monarch-only
// endpoints work without an LLM key and pick up newly connected credentials
// without restarting `itemize serve`.
type MonarchProvider func() (*monarch.Client, error)

// Base provides shared functionality for all handlers.
type Base struct {
	repo storage.Repository
}

// NewBase creates a new base handler with the given repository.
func NewBase(repo storage.Repository) *Base {
	return &Base{repo: repo}
}

// WriteJSON writes a JSON response with the given status code.
func (b *Base) WriteJSON(w http.ResponseWriter, status int, data interface{}) {
	dto.WriteJSON(w, status, data)
}

// WriteError writes an error response with the given status code.
func (b *Base) WriteError(w http.ResponseWriter, status int, err dto.APIError) {
	dto.WriteError(w, status, err)
}

// DecodeJSONBody enforces Content-Type: application/json (415), bounds the
// request body to maxBytes (413), and decodes a single strict JSON value
// (DisallowUnknownFields and trailing-token rejection -> 400). When allowEmpty
// is true, a nil or empty (io.EOF) body succeeds without modifying dst.
func (b *Base) DecodeJSONBody(w http.ResponseWriter, r *http.Request, maxBytes int64, allowEmpty bool, dst any) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		b.WriteError(w, http.StatusUnsupportedMediaType, dto.UnsupportedMediaTypeError("Content-Type must be application/json"))
		return false
	}
	if r.Body == nil {
		if allowEmpty {
			return true
		}
		b.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid request body"))
		return false
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		if allowEmpty && errors.Is(err, io.EOF) {
			return true
		}
		b.writeDecodeError(w, err)
		return false
	}

	var extra struct{}
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		b.writeDecodeError(w, err)
		return false
	}
	return true
}

func (b *Base) writeDecodeError(w http.ResponseWriter, err error) {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		b.WriteError(w, http.StatusRequestEntityTooLarge, dto.PayloadTooLargeError("request body too large"))
		return
	}
	b.WriteError(w, http.StatusBadRequest, dto.BadRequestError("invalid request body"))
}

// ParseIntParam parses an integer query parameter with a default value.
func ParseIntParam(r *http.Request, name string, defaultVal int) int {
	val := r.URL.Query().Get(name)
	if val == "" {
		return defaultVal
	}
	parsed, err := strconv.Atoi(val)
	if err != nil {
		return defaultVal
	}
	return parsed
}

// ParseBoolParam parses a boolean query parameter with a default value.
func ParseBoolParam(r *http.Request, name string, defaultVal bool) bool {
	parsed, err := ParseStrictBoolParam(r, name, defaultVal)
	if err != nil {
		return defaultVal
	}
	return parsed
}

// ParseOptionalBoolParam parses an optional tri-state boolean query parameter.
// It returns (nil, nil) when the parameter is absent or blank, (&val, nil) when
// valid, and (nil, err) when a non-empty value is not a valid boolean.
func ParseOptionalBoolParam(r *http.Request, name string) (*bool, error) {
	val := strings.TrimSpace(r.URL.Query().Get(name))
	if val == "" {
		return nil, nil
	}
	parsed, err := strconv.ParseBool(val)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

// ParseStrictBoolParam parses an optional boolean query parameter, returning an
// error if a non-empty value is not a valid boolean.
func ParseStrictBoolParam(r *http.Request, name string, defaultVal bool) (bool, error) {
	parsed, err := ParseOptionalBoolParam(r, name)
	if err != nil {
		return false, err
	}
	if parsed == nil {
		return defaultVal, nil
	}
	return *parsed, nil
}
