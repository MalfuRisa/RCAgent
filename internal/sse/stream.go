// Package sse reads text/event-stream data frames.
package sse

import (
	"bufio"
	"io"
	"strings"
)

type Stream struct {
	lines *bufio.Scanner
}

func New(r io.Reader) *Stream {
	lines := bufio.NewScanner(r)
	lines.Buffer(make([]byte, 4096), 16<<20)
	return &Stream{lines: lines}
}

func (s *Stream) Next() (string, error) {
	var data []string
	for s.lines.Scan() {
		line := strings.TrimPrefix(s.lines.Text(), "\ufeff")
		if line == "" {
			if len(data) != 0 {
				return strings.Join(data, "\n"), nil
			}
			continue
		}
		if value, ok := strings.CutPrefix(line, "data:"); ok {
			data = append(data, strings.TrimPrefix(value, " "))
		} else if line == "data" {
			data = append(data, "")
		}
	}
	if err := s.lines.Err(); err != nil {
		return "", err
	}
	if len(data) != 0 {
		return strings.Join(data, "\n"), nil
	}
	return "", io.EOF
}
