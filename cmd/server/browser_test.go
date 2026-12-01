package main

import "testing"

func TestBrowserAutoOpenEnabled(t *testing.T) {
	t.Setenv("WB2A_NO_BROWSER", "")
	t.Setenv("WB2A_OPEN_BROWSER", "")

	if !browserAutoOpenEnabled("windows") {
		t.Fatal("windows should auto-open by default")
	}
	if browserAutoOpenEnabled("linux") {
		t.Fatal("linux should not auto-open by default")
	}

	t.Setenv("WB2A_OPEN_BROWSER", "1")
	if !browserAutoOpenEnabled("linux") {
		t.Fatal("WB2A_OPEN_BROWSER=1 should enable linux auto-open")
	}

	t.Setenv("WB2A_NO_BROWSER", "1")
	if browserAutoOpenEnabled("windows") || browserAutoOpenEnabled("linux") {
		t.Fatal("WB2A_NO_BROWSER=1 should disable auto-open everywhere")
	}
}
