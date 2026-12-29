package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
)

// maxAuthBody bounds the JSON body of the sign-in, account and identity
// settings routes. The first three of them answer callers nobody has
// identified yet, so what they send must never decide how much memory a
// replica uses; a real body here is a few hundred bytes.
const maxAuthBody = 64 << 10

// decodeAuthJSON reads one JSON value of at most maxAuthBody bytes into dst.
// Unlike decodeJSON it accepts unknown fields, as these routes always have.
func decodeAuthJSON(w http.ResponseWriter, r *http.Request, dst any) *APIError {
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAuthBody)).Decode(dst)
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return newError(http.StatusRequestEntityTooLarge, CodeInvalidRequest, "invalid_request_error", "The request body is larger than 64 KB.")
	}
	if err != nil {
		return ErrInvalidRequest("invalid JSON body")
	}
	return nil
}
