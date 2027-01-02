package web

import (
	"context"
	"regexp"
	"testing"
)

// TestSidebarResizeHandle verifies the resizable desktop conversation sidebar
// (#576): the shared shell loads sidebar-resize.js and puts a focusable
// separator handle inside the sidebar.
func TestSidebarResizeHandle(t *testing.T) {
	srv, _, _ := newTestServer(t)
	body := get(t, srv, "/").Body.String()

	for _, want := range []string{
		`<script src="/static/sidebar-resize.js" defer></script>`,
		`id="sidebar-resize"`,
		`class="sidebar-resize-handle"`,
		`role="separator"`,
		`aria-label="Resize conversation sidebar"`,
		`aria-orientation="vertical"`,
		`aria-valuemin="240"`,
		`tabindex="0"`,
	} {
		if !contains(body, want) {
			t.Errorf("sidebar resize control missing %q", want)
		}
	}
}

// TestSidebarConversationCountAndDate verifies each conversation row shows its
// message count in the avatar circle and its latest message date beside the
// name, with an accessible message-count label (#576).
func TestSidebarConversationCountAndDate(t *testing.T) {
	srv, st, _ := newTestServer(t)
	convs, err := st.ListConversations(context.Background())
	if err != nil {
		t.Fatalf("list conversations: %v", err)
	}
	if len(convs) == 0 {
		t.Fatal("fixture store has no conversations")
	}
	body := get(t, srv, "/").Body.String()

	// The circle text is abbrevCount's output: comma-grouped below 100k, then
	// NNNk / X.YM. Capture the optional k/M suffix and the decimal point too.
	countRe := regexp.MustCompile(`class="avatar-mono avatar-count[^"]*"[^>]*aria-hidden="true">\s*([0-9][0-9,.]*[kM]?)`)
	matches := countRe.FindAllStringSubmatch(body, -1)
	if len(matches) == 0 {
		t.Fatal("sidebar rows do not render the message count in the avatar circle")
	}
	rendered := make(map[string]bool, len(matches))
	for _, m := range matches {
		rendered[m[1]] = true
	}
	for _, c := range convs {
		wantCount, err := abbrevCount(c.MessageCount)
		if err != nil {
			t.Fatalf("abbrevCount(%d): %v", c.MessageCount, err)
		}
		if !rendered[wantCount] {
			t.Errorf("sidebar missing avatar count %q for %q", wantCount, c.Name)
		}
		if c.LastTS == "" {
			continue
		}
		wantTime := `<time class="conv-last-date shrink-0" datetime="` + dateKey(c.LastTS) +
			`" title="Latest message: ` + dateLabel(c.LastTS) + `">` + dateKey(c.LastTS) + `</time>`
		if !contains(body, wantTime) {
			t.Errorf("sidebar missing latest date for %q: %q", c.Name, wantTime)
		}
	}
	if !regexp.MustCompile(`class="sr-only">[0-9,]+ messages</span>`).MatchString(body) {
		t.Error("sidebar rows missing the accessible message-count label")
	}
	if contains(body, `class="conv-count`) {
		t.Error("sidebar still renders the replaced conv-count span")
	}
}
