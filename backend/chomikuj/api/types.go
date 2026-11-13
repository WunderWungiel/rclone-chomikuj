package api

import (
	"encoding/json"
	"errors"
	"fmt"
)

// ErrCloudflare is returned when the API answers with a Cloudflare challenge.
var ErrCloudflare = errors.New("chomikuj: blocked by Cloudflare challenge (try a different user_agent or network)")

// Error is a non-2xx response from the API.
type Error struct {
	Status  int    // HTTP status
	Code    int    // API error code, 0 if none
	Message string // API error message
}

// Error implements error.
func (e *Error) Error() string {
	return fmt.Sprintf("chomikuj API error: HTTP %d, code %d: %s", e.Status, e.Code, e.Message)
}

// ParseError builds an Error from an HTTP status and response body.
func ParseError(status int, body []byte) *Error {
	e := &Error{Status: status}
	var v struct {
		Code     int    `json:"Code"`
		Message  string `json:"Message"`
		MessageL string `json:"message"`
	}
	if err := json.Unmarshal(body, &v); err == nil {
		e.Code = v.Code
		e.Message = v.Message
		if e.Message == "" {
			e.Message = v.MessageL
		}
		return e
	}
	e.Message = string(body)
	if len(e.Message) > 200 {
		e.Message = e.Message[:200] + "..."
	}
	return e
}

// LoginRequest is the body of POST /api/v3/account/login.
type LoginRequest struct {
	AccountName string `json:"AccountName"`
	Password    string `json:"Password"`
}

// LoginResponse is the response of POST /api/v3/account/login.
type LoginResponse struct {
	APIKey      string      `json:"ApiKey"`
	AccountID   json.Number `json:"AccountId"`
	AccountName string      `json:"AccountName"`
}
