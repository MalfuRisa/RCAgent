// Package archive stores public run events, results, and source receipts.
package archive

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

type Redactor struct {
	secrets []string
}

func NewRedactor(values ...string) Redactor {
	var secrets []string
	for _, value := range values {
		if value != "" && !slices.Contains(secrets, value) {
			secrets = append(secrets, value)
		}
	}
	slices.SortFunc(secrets, func(a, b string) int { return len(b) - len(a) })
	return Redactor{secrets}
}
func (r Redactor) Text(s string) string {
	for _, secret := range r.secrets {
		s = strings.ReplaceAll(s, secret, "[REDACTED]")
	}
	return s
}
func (r Redactor) JSON(value any) ([]byte, error) {
	data, err := contract.JSON(value)
	if err != nil {
		return nil, err
	}
	var decoded any
	if err = contract.Decode(data, &decoded); err != nil {
		return nil, err
	}
	return contract.JSON(r.clean(decoded))
}
func (r Redactor) clean(v any) any {
	switch value := v.(type) {
	case string:
		return r.Text(value)
	case map[string]any:
		clean := make(contract.Object, len(value))
		for key, item := range value {
			switch strings.ToLower(key) {
			case "reasoning_content", "reasoning_details", "authorization":
				continue
			}
			clean[r.Text(key)] = r.clean(item)
		}
		return clean
	case []any:
		for i, item := range value {
			value[i] = r.clean(item)
		}
		return value
	default:
		return v
	}
}

type Event struct {
	Type           string          `json:"type"`
	Event          string          `json:"event"`
	EventID        string          `json:"event_id"`
	Role           string          `json:"role"`
	RunID          string          `json:"run_id"`
	IncidentID     string          `json:"incident_id,omitempty"`
	ConversationID string          `json:"conversation_id,omitempty"`
	MessageID      string          `json:"message_id,omitempty"`
	Seq            int64           `json:"seq"`
	Sequence       int64           `json:"sequence"`
	At             string          `json:"at"`
	Timestamp      float64         `json:"timestamp"`
	Elapsed        float64         `json:"elapsed_seconds"`
	Text           string          `json:"text,omitempty"`
	SourceIDs      []string        `json:"source_ids,omitempty"`
	NextChecks     []string        `json:"next_checks,omitempty"`
	Payload        contract.Object `json:"payload"`
}

type Journal struct {
	mu     sync.Mutex
	queue  chan []byte
	done   chan struct{}
	closed bool
	err    error
	next   int64
	start  time.Time
	base   Event
	redact Redactor
}

func OpenJournal(path string, identity Event, redact Redactor, started time.Time) (*Journal, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	j := &Journal{queue: make(chan []byte, 128), done: make(chan struct{}), start: started, base: identity, redact: redact}
	go j.write(f)
	return j, nil
}
func (j *Journal) write(file *os.File) {
	defer close(j.done)
	buf := bufio.NewWriterSize(file, 32*1024)
	for record := range j.queue {
		if j.err == nil {
			_, j.err = buf.Write(record)
		}
	}
	j.err = errors.Join(j.err, buf.Flush(), file.Sync(), file.Close())
}
func (j *Journal) Emit(kind, role string, payload contract.Object) error {
	_, err := j.Record(kind, role, payload)
	return err
}

func (j *Journal) Record(kind, role string, payload contract.Object) ([]byte, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return nil, os.ErrClosed
	}
	j.next++
	e := j.base
	e.Type, e.Role, e.Seq = kind, role, j.next
	e.Event, e.Sequence, e.EventID = kind, j.next, contract.ID("event")
	e.ConversationID = e.IncidentID
	now := time.Now()
	e.At, e.Elapsed, e.Timestamp = now.UTC().Format(time.RFC3339Nano), now.Sub(j.start).Seconds(), float64(now.UnixNano())/1e9
	e.Text = contract.String(payload["text"])
	e.SourceIDs = contract.Strings(payload["source_ids"])
	e.NextChecks = contract.Strings(payload["next_checks"])
	e.Payload = payload
	data, err := j.redact.JSON(e)
	if err != nil {
		return nil, err
	}
	j.queue <- append(data, '\n')
	return data, nil
}
func (j *Journal) Close() error {
	j.mu.Lock()
	if !j.closed {
		j.closed = true
		close(j.queue)
	}
	j.mu.Unlock()
	<-j.done
	return j.err
}

func AtomicWrite(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".receipt-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if err = errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func WriteJSON(path string, value any, redact Redactor) error {
	data, err := redact.JSON(value)
	if err != nil {
		return err
	}
	var pretty bytes.Buffer
	if err = json.Indent(&pretty, data, "", "  "); err != nil {
		return err
	}
	return AtomicWrite(path, append(pretty.Bytes(), '\n'))
}
