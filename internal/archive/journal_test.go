package archive

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestJournalDrainsInOrderAndRedacts(t *testing.T) {
	file := filepath.Join(t.TempDir(), "events.jsonl")
	j, err := OpenJournal(file, Event{RunID: "run_test"}, NewRedactor("private-token"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	for i := 0; i < 12; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			for n := 0; n < 20; n++ {
				if err := j.Emit("evidence", "worker", map[string]any{"text": "private-token", "reasoning_content": "hidden"}); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	group.Wait()
	if err = j.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	var count int64
	for scan.Scan() {
		count++
		var event Event
		if err = json.Unmarshal(scan.Bytes(), &event); err != nil || event.Seq != count || event.RunID != "run_test" {
			t.Fatalf("event %s %v", scan.Bytes(), err)
		}
		if strings.Contains(scan.Text(), "private-token") || strings.Contains(scan.Text(), "reasoning_content") {
			t.Fatalf("unredacted event %s", scan.Text())
		}
	}
	if scan.Err() != nil || count != 240 {
		t.Fatalf("got %d events %v", count, scan.Err())
	}
}
