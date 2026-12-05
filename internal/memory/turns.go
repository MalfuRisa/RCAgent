package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

const Lease = 30 * time.Second
const HeartbeatInterval = 8 * time.Second

var incidentID = regexp.MustCompile(`^incident_[a-f0-9]{32}$`)
var runID = regexp.MustCompile(`^run_[a-f0-9]{32}$`)
var messageID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

var ErrUnavailable = errors.New("调查编号不存在，或当前配置没有读取权限。请核对编号及访问配置。")
var ErrConflict = errors.New("该 message_id 已对应另一条输入，请使用新的消息编号。")

func ValidIncident(id string) bool { return incidentID.MatchString(id) }
func ValidRun(id string) bool      { return runID.MatchString(id) }

func AccessScope(namespaces []string, env func(string) string) string {
	sorted := slices.Clone(namespaces)
	slices.Sort(sorted)
	vars := contract.Object{}
	for _, key := range []string{
		"RCAGENT_WORKSPACE_PRINCIPAL", "RCAGENT_MCP_PROFILE", "RCAGENT_BUSINESS_MCP_URL",
		"RCAGENT_BUSINESS_MCP_TOKEN", "RCAGENT_BUSINESS_BACKEND_URL", "RCAGENT_NATIVE_MCP_URL",
		"RCAGENT_NATIVE_MCP_TOKEN", "RCAGENT_V5_QUERIES_HTTP_URL",
	} {
		vars[key] = env(key)
	}
	body, _ := contract.PythonJSON([]any{sorted, vars})
	return archive.Hash(body)
}

type Admission struct {
	Turn
	New      bool
	History  []Turn
	Received time.Time
}

func (s *Store) Admit(ctx context.Context, owner string, namespaces []string, input contract.Input) (Admission, error) {
	incident := contract.String(input["incident_id"])
	if input["incident_id"] != nil && !ValidIncident(incident) {
		return Admission{}, ErrUnavailable
	}
	msg := contract.String(input["message_id"])
	if input["message_id"] != nil && input["message_id"] != "" && !messageID.MatchString(msg) {
		return Admission{}, errors.New("message_id 仅支持字母、数字、下划线或短横线，最多 128 字符。")
	}
	if msg == "" {
		msg = contract.ID("message")
	}
	if input.Question() == "" {
		return Admission{}, errors.New("请输入自然语言调查问题。")
	}
	if mode, ok := input["review_mode"]; ok && mode != "program" && mode != "focused" {
		return Admission{}, errors.New("review_mode must be program or focused")
	}
	ns := contract.String(input["target_namespace"])
	if ns != "" && !slices.Contains(namespaces, "*") && !slices.Contains(namespaces, ns) {
		return Admission{}, ErrUnavailable
	}
	payload := contract.Object{}
	for _, key := range []string{
		"incident_text", "task", "app_summary", "target_cluster", "target_namespace",
		"target_resource", "query_window", "review_mode", "deadline", "metric_query", "client", "server",
	} {
		if v, ok := input[key]; ok {
			payload[key] = v
		}
	}
	encoded, err := contract.PythonJSON(payload)
	if err != nil {
		return Admission{}, err
	}
	var admission Admission
	err = s.transaction(ctx, func(conn *sql.Conn) error {
		if incident == "" {
			err := conn.QueryRowContext(ctx, "SELECT incident_id FROM incident_turns WHERE owner=? AND message_id=? AND seq=1", owner, msg).Scan(&incident)
			if errors.Is(err, sql.ErrNoRows) {
				incident = contract.ID("incident")
				if _, err = conn.ExecContext(ctx, "INSERT INTO incidents (id,scope) VALUES (?,?)", incident, owner); err != nil {
					return err
				}
			} else if err != nil {
				return err
			}
		} else {
			var scope string
			err := conn.QueryRowContext(ctx, "SELECT scope FROM incidents WHERE id=?", incident).Scan(&scope)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && scope != owner) {
				return ErrUnavailable
			}
			if err != nil {
				return err
			}
		}
		now := unixNow()
		if _, err := conn.ExecContext(ctx, `UPDATE incident_turns SET status='interrupted' WHERE incident_id=? AND status='running' AND lease_until<=?`, incident, now); err != nil {
			return err
		}
		rows, err := queryTurns(ctx, conn, "WHERE incident_id=? AND owner=? ORDER BY seq", incident, owner)
		if err != nil {
			return err
		}
		hash := archive.Hash(encoded)
		seq := 1
		for _, row := range rows {
			if row.MessageID == msg {
				if row.Hash != hash {
					return ErrConflict
				}
				admission = Admission{Turn: row}
				return nil
			}
			if row.Status == "delivered" {
				admission.History = append(admission.History, row)
			}
			seq = row.Seq + 1
		}
		if len(rows) > 0 && rows[len(rows)-1].Status == "running" {
			admission = Admission{Turn: rows[len(rows)-1]}
			return nil
		}
		run := contract.String(input["run_id"])
		if input["run_id"] != nil && !messageID.MatchString(run) {
			return errors.New("无效运行编号。")
		}
		if run == "" {
			run = contract.ID("run")
		}
		var exists int
		err = conn.QueryRowContext(ctx, "SELECT 1 FROM incident_turns WHERE run_id=?", run).Scan(&exists)
		if err == nil {
			return errors.New("运行编号已使用。")
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		t := Turn{IncidentID: incident, Seq: seq, MessageID: msg, RunID: run, Owner: owner, Hash: hash, Input: encoded,
			Status: "running", LeaseUntil: now + Lease.Seconds()}
		_, err = conn.ExecContext(ctx, `INSERT INTO incident_turns
			(incident_id,seq,message_id,run_id,owner,request_hash,input,status,lease_until)
			VALUES (?,?,?,?,?,?,?,?,?)`, t.IncidentID, t.Seq, t.MessageID, t.RunID, t.Owner, t.Hash, string(t.Input), t.Status, t.LeaseUntil)
		if err != nil {
			return err
		}
		admission.Turn, admission.New = t, true
		return nil
	})
	return admission, err
}

func unixNow() float64 { return float64(time.Now().UnixNano()) / 1e9 }

func (s *Store) Renew(ctx context.Context, t Turn) (bool, error) {
	now := unixNow()
	return s.update(ctx, `UPDATE incident_turns SET lease_until=?
		WHERE owner=? AND incident_id=? AND seq=? AND run_id=? AND status='running' AND lease_until>?`,
		now+Lease.Seconds(), t.Owner, t.IncidentID, t.Seq, t.RunID, now)
}
func (s *Store) Deliver(ctx context.Context, t Turn, delivery, memory, summary []byte) (bool, error) {
	var compressed any
	if len(summary) > 0 {
		compressed = string(summary)
	}
	return s.update(ctx, `UPDATE incident_turns SET status='delivered',delivery=?,memory=?,summary=?
		WHERE owner=? AND incident_id=? AND seq=? AND run_id=? AND status='running' AND lease_until>?`,
		string(delivery), string(memory), compressed, t.Owner, t.IncidentID, t.Seq, t.RunID, unixNow())
}
func (s *Store) Interrupt(ctx context.Context, t Turn) error {
	_, err := s.update(ctx, `UPDATE incident_turns SET status='interrupted'
		WHERE owner=? AND incident_id=? AND seq=? AND run_id=? AND status='running'`,
		t.Owner, t.IncidentID, t.Seq, t.RunID)
	return err
}
func (s *Store) Keep(ctx context.Context, t Turn, cancel context.CancelCauseFunc) {
	ticker := time.NewTicker(HeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ok, err := s.Renew(ctx, t)
			if err != nil {
				cancel(fmt.Errorf("turn heartbeat: %w", err))
				return
			}
			if !ok {
				cancel(errors.New("turn lease lost"))
				return
			}
		}
	}
}
