package archive

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

var sourceID = regexp.MustCompile(`^source_[a-f0-9]{32}$`)

func ValidSourceID(id string) bool { return sourceID.MatchString(id) }

type Meta struct {
	ID           string          `json:"source_id"`
	Tool         string          `json:"tool_name"`
	Status       string          `json:"status"`
	Family       string          `json:"mcp_source"`
	QueryID      string          `json:"query_id,omitempty"`
	CancelReason string          `json:"cancel_reason,omitempty"`
	Arguments    contract.Object `json:"arguments"`
	Context      contract.Object `json:"source_context,omitempty"`
	RawPath      string          `json:"raw_path"`
	Origin       contract.Object `json:"origin,omitempty"`
	Hash         string          `json:"sha256,omitempty"`
	FinishedAt   float64         `json:"finished_at"`
	RecordedID   string          `json:"recorded_source_id,omitempty"`
}
type Source struct {
	Meta
	Raw json.RawMessage `json:"-"`
}
type Archive struct {
	Root    string
	Redact  Redactor
	Journal *Journal
	mu      sync.RWMutex
	sources map[string]Source
	order   []string
}

func Open(root string, identity Event, redact Redactor, started time.Time) (*Archive, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"sources", "tasks"} {
		if err = os.MkdirAll(filepath.Join(root, name), 0700); err != nil {
			return nil, err
		}
	}
	j, err := OpenJournal(filepath.Join(root, "events.jsonl"), identity, redact, started)
	if err != nil {
		return nil, err
	}
	return &Archive{Root: root, Redact: redact, Journal: j, sources: map[string]Source{}}, nil
}

func (a *Archive) Store(meta Meta, raw json.RawMessage) (Source, error) {
	meta.ID = contract.ID("source")
	meta.RawPath = filepath.Join(a.Root, "sources", meta.ID+".json")
	meta.FinishedAt = float64(time.Now().UnixNano()) / 1e9
	clean, err := a.Redact.Raw(raw)
	if err != nil {
		return Source{}, err
	}
	meta.Hash = Hash(clean)
	meta, err = cleanMeta(meta, a.Redact)
	if err != nil {
		return Source{}, err
	}
	if err = AtomicWrite(meta.RawPath, clean); err != nil {
		return Source{}, err
	}
	source := Source{meta, clean}
	a.mu.Lock()
	a.sources[meta.ID] = source
	a.order = append(a.order, meta.ID)
	a.mu.Unlock()
	return copied(source), nil
}

func cleanMeta(meta Meta, redact Redactor) (Meta, error) {
	body, err := redact.JSON(meta)
	if err != nil {
		return Meta{}, err
	}
	var clean Meta
	err = contract.Decode(body, &clean)
	// Actual local paths remain usable even if text in the path happened to
	// match a configured endpoint key.
	clean.RawPath = meta.RawPath
	return clean, err
}

func Hash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (a *Archive) Mount(meta Meta, raw json.RawMessage) error {
	if !ValidSourceID(meta.ID) || len(meta.Origin) == 0 || meta.Hash == "" || Hash(raw) != meta.Hash || !json.Valid(raw) {
		return errors.New("historical source is invalid or its original bytes changed")
	}
	meta, err := cleanMeta(meta, a.Redact)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.sources[meta.ID]; !ok {
		a.sources[meta.ID] = Source{meta, slices.Clone(raw)}
		a.order = append(a.order, meta.ID)
	}
	return nil
}

func copied(s Source) Source {
	return Source{copyMeta(s.Meta), slices.Clone(s.Raw)}
}

func copyMeta(source Meta) Meta {
	body, _ := contract.JSON(source)
	var meta Meta
	_ = contract.Decode(body, &meta)
	return meta
}

func (a *Archive) Get(id string) (Source, bool) {
	a.mu.RLock()
	s, ok := a.sources[id]
	a.mu.RUnlock()
	if !ok {
		return Source{}, false
	}
	return copied(s), true
}

func (a *Archive) All() []Source {
	a.mu.RLock()
	items := make([]Source, 0, len(a.order))
	for _, id := range a.order {
		items = append(items, a.sources[id])
	}
	a.mu.RUnlock()
	for i := range items {
		items[i] = copied(items[i])
	}
	return items
}

func (a *Archive) Index() []Meta {
	a.mu.RLock()
	meta := make([]Meta, 0, len(a.order))
	for _, id := range a.order {
		meta = append(meta, a.sources[id].Meta)
	}
	a.mu.RUnlock()
	for i := range meta {
		meta[i] = copyMeta(meta[i])
	}
	return meta
}

func (a *Archive) Save(name string, value any) error {
	path, err := a.path(name)
	if err != nil {
		return err
	}
	return WriteJSON(path, value, a.Redact)
}
func (a *Archive) SaveText(name, text string) error {
	path, err := a.path(name)
	if err != nil {
		return err
	}
	return AtomicWrite(path, []byte(a.Redact.Text(text)))
}

func (a *Archive) path(name string) (string, error) {
	if !filepath.IsLocal(name) || name == "." {
		return "", fmt.Errorf("invalid archive entry %q", name)
	}
	full := filepath.Join(a.Root, name)
	if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
		return "", err
	}
	return full, nil
}

func (a *Archive) Search(query, scope string) contract.Object {
	if scope == "" {
		scope = "current"
	}
	result := contract.Object{"scope": scope, "results": []contract.Object{}}
	historical := scope == "history"
	if !historical && scope != "current" {
		result["error"] = "scope must be current or history"
		return result
	}
	query = strings.ToLower(query)
	var hits []contract.Object
	visible := 0
	for _, s := range a.All() {
		if (len(s.Origin) != 0) != historical {
			continue
		}
		visible++
		if !strings.Contains(strings.ToLower(string(s.Raw)), query) || len(hits) == 20 {
			continue
		}
		row := contract.Object{"source_id": s.ID, "read_entry": contract.Object{"source_id": s.ID}, "historical": historical}
		if historical {
			row["origin"] = s.Origin
		}
		hits = append(hits, row)
	}
	if len(hits) != 0 {
		result["results"] = hits
	}
	if historical {
		result["historical"] = true
	}
	if visible == 0 {
		result["notice"] = "当前材料集为空，请直接查监控或派工"
	}
	return result
}

// Raw redacts a JSON response while retaining the source's object order.
func (r Redactor) Raw(data []byte) ([]byte, error) {
	if !json.Valid(data) {
		return nil, errors.New("invalid JSON source receipt")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	return r.rawValue(d)
}

func (r Redactor) rawValue(d *json.Decoder) ([]byte, error) {
	token, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'), json.Delim('['):
		object := token == json.Delim('{')
		var out bytes.Buffer
		out.WriteByte(byte(token.(json.Delim)))
		first := true
		for d.More() {
			var key string
			if object {
				k, err := d.Token()
				if err != nil {
					return nil, err
				}
				key = k.(string)
			}
			value, err := r.rawValue(d)
			if err != nil {
				return nil, err
			}
			if object {
				switch strings.ToLower(key) {
				case "reasoning_content", "reasoning_details", "authorization":
					continue
				}
			}
			if !first {
				out.WriteByte(',')
			}
			first = false
			if object {
				k, _ := contract.JSON(r.Text(key))
				out.Write(k)
				out.WriteByte(':')
			}
			out.Write(value)
		}
		end, err := d.Token()
		if err != nil {
			return nil, err
		}
		out.WriteByte(byte(end.(json.Delim)))
		return out.Bytes(), nil
	default:
		if s, ok := token.(string); ok {
			token = r.Text(s)
		}
		return contract.JSON(token)
	}
}
