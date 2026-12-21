package httpx

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWriteErrorSanitizesUnexpectedErrors(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteError(rec, errors.New("pq: relation secret_table does not exist at 10.0.0.5"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	var body struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.Msg != "internal server error" {
		t.Fatalf("msg = %q, want %q", body.Msg, "internal server error")
	}

	// Intentional HTTPError 4xx messages must remain intact.
	rec = httptest.NewRecorder()
	WriteError(rec, NewHTTPError(http.StatusBadRequest, "invalid input"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.Msg != "invalid input" {
		t.Fatalf("msg = %q, want %q", body.Msg, "invalid input")
	}
}
