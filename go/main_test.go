package main

import "testing"

func TestCallErrorsAreSpecific(t *testing.T) {
	if e := callError(false, true, 1); e == nil || e.Code != "invalid_request" || e.HTTPStatus != 400 {
		t.Fatalf("missing method: %+v", e)
	}
	if e := callError(true, false, 1); e == nil || e.Code != "invalid_request" || e.HTTPStatus != 400 {
		t.Fatalf("missing payload: %+v", e)
	}
	if e := callError(true, true, maxPluginRequestBytes+1); e == nil || e.Code != "request_too_large" || e.HTTPStatus != 413 {
		t.Fatalf("oversized request: %+v", e)
	}
	if e := callError(true, true, maxPluginRequestBytes); e != nil {
		t.Fatalf("max size must be accepted: %+v", e)
	}
	if e := callError(true, true, 65<<20); e != nil {
		t.Fatalf("65 MiB request must be accepted: %+v", e)
	}
}
