package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSourcePreviewTruncatesWithoutSplittingCharacters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source.json")
	text := strings.Repeat("微", previewLimit+1)
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	preview, truncated, err := readPreview(path)
	if err != nil || !truncated || !utf8.ValidString(preview) || utf8.RuneCountInString(preview) != previewLimit {
		t.Fatalf("truncated=%t, characters=%d, error=%v", truncated, utf8.RuneCountInString(preview), err)
	}
}
