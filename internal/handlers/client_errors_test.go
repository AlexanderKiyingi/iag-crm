package handlers

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestClientErrorDetail(t *testing.T) {
	got := ClientErrorDetail(ClientErrorInput{Title: " Not saved ", Detail: "line one\nline two\x00", Path: "/crm/quotes"})
	if want := "Not saved — line one line two · on /crm/quotes"; got != want {
		t.Fatalf("detail = %q, want %q", got, want)
	}
	if got := ClientErrorDetail(ClientErrorInput{Title: "Same", Detail: "Same"}); got != "Same" {
		t.Fatalf("a detail equal to the title is not repeated: %q", got)
	}
	long := ClientErrorDetail(ClientErrorInput{Title: "x", Detail: strings.Repeat("é", 5000)})
	if n := utf8.RuneCountInString(long); n > clientErrorTitleMax+clientErrorDetailMax+10 {
		t.Fatalf("detail not clipped: %d runes", n)
	}
	if !strings.HasSuffix(long, "…") {
		t.Fatalf("a clipped detail ends with an ellipsis")
	}
}

func TestClientErrorLimiter(t *testing.T) {
	var l clientErrorLimiter
	now := time.Now()
	for i := 0; i < clientErrorBurst; i++ {
		if !l.allow("rep@iag", now) {
			t.Fatalf("entry %d refused inside the burst", i+1)
		}
	}
	if l.allow("rep@iag", now) {
		t.Fatalf("entry past the burst was allowed")
	}
	if !l.allow("other@iag", now) {
		t.Fatalf("one person's limit blocked another")
	}
	if !l.allow("rep@iag", now.Add(clientErrorWindow+time.Second)) {
		t.Fatalf("limit did not reset after the window")
	}
}
