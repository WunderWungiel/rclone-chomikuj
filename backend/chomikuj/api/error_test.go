package api

import (
	"errors"
	"strings"
	"testing"
)

func TestErrorString(t *testing.T) {
	var err error = &Error{Status: 401, Code: 2, Message: "password required"}
	for _, want := range []string{"401", "2", "password required"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q missing %q", err.Error(), want)
		}
	}
	var e *Error
	if !errors.As(err, &e) || e.Code != 2 {
		t.Error("errors.As failed")
	}
}

func TestParseError(t *testing.T) {
	e := ParseError(400, []byte(`{"Code":7,"Message":"bad"}`))
	if e.Status != 400 || e.Code != 7 || e.Message != "bad" {
		t.Errorf("got %+v", e)
	}
	e = ParseError(500, []byte(`{"message":"lower"}`))
	if e.Message != "lower" {
		t.Errorf("got %+v", e)
	}
	e = ParseError(502, []byte(`not json`))
	if e.Status != 502 || e.Message != "not json" {
		t.Errorf("got %+v", e)
	}
}
