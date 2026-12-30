package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// exportPagerContent writes plain unstyled pager text to a timestamped file in
// dir (or the current directory when dir is empty) and returns the path.
func exportPagerContent(dir, title, ext, text string) (string, error) {
	if text == "" {
		return "", fmt.Errorf("nothing to export")
	}
	if dir == "" {
		dir = "."
	}
	safe := sanitizeFileToken(title)
	if safe == "" {
		safe = "output"
	}
	if ext == "" {
		ext = "txt"
	}
	name := fmt.Sprintf("ku-%s-%s.%s", safe, time.Now().Format("20060102-150405"), ext)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(text+"\n"), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

func sanitizeFileToken(s string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		default:
			if !prevDash && b.Len() > 0 {
				b.WriteByte('-')
				prevDash = true
			}
		}
		if b.Len() >= 48 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}
