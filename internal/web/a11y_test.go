package web

import (
	"context"
	"strings"
	"testing"
)

// TestPresenceDotSourceLabels (#79): the source-colored presence dot lives
// inside the aria-hidden monogram, and its title= only surfaces on hover —
// so the source needs a hover-free sr-only label on both the sidebar rows
// and the transcript header.
func TestPresenceDotSourceLabels(t *testing.T) {
	srv, st, _ := newTestServer(t)
	conv, _ := st.GetConversation(context.Background(), "Harper")
	if conv == nil {
		t.Fatal("fixture conversation missing")
	}
	home := get(t, srv, "/").Body.String()
	if !strings.Contains(home, `class="sr-only">Source: `) {
		t.Error("sidebar rows lost the sr-only source label")
	}
	page := get(t, srv, "/c/"+itoa(conv.ID)).Body.String()
	if !strings.Contains(page, `class="sr-only">Source: `) {
		t.Error("transcript header lost the sr-only source label")
	}
}
