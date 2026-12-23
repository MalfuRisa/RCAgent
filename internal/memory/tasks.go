package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

const taskSchema = `
CREATE TABLE IF NOT EXISTS run_tasks (
    run_id TEXT NOT NULL REFERENCES incident_turns(run_id),
    task_id TEXT NOT NULL,
    family TEXT NOT NULL,
    return_mode TEXT NOT NULL,
    status TEXT NOT NULL,
    assessment TEXT NOT NULL,
    spec TEXT NOT NULL,
    result TEXT NOT NULL,
    gaps TEXT NOT NULL,
    recorded_at REAL NOT NULL,
    PRIMARY KEY (run_id, task_id));
CREATE TABLE IF NOT EXISTS run_task_sources (
    run_id TEXT NOT NULL,
    task_id TEXT NOT NULL,
    source_id TEXT NOT NULL,
    origin_run_id TEXT NOT NULL,
    PRIMARY KEY (run_id, task_id, source_id, origin_run_id),
    FOREIGN KEY (run_id, task_id) REFERENCES run_tasks(run_id, task_id));
`

// TaskSourceRef binds a task to a source in either the current run or an
// earlier run in the same incident.
type TaskSourceRef struct {
	SourceID    string `json:"source_id"`
	OriginRunID string `json:"origin_run_id"`
}

// TaskRecord is one settled task payload committed in a short transaction.
type TaskRecord struct {
	TaskID     string          `json:"task_id"`
	Family     string          `json:"family"`
	ReturnMode string          `json:"return_mode"`
	Status     string          `json:"status"`
	Assessment string          `json:"assessment"`
	Spec       json.RawMessage `json:"spec"`
	Result     json.RawMessage `json:"result"`
	Gaps       json.RawMessage `json:"gaps"`
	Sources    []TaskSourceRef `json:"sources"`
}

func (s *Store) CommitTask(ctx context.Context, turn Turn, rec TaskRecord) error {
	if rec.TaskID == "" {
		return errors.New("task_id is required")
	}
	spec := fallbackJSON(rec.Spec, "{}")
	result := fallbackJSON(rec.Result, "{}")
	gaps := fallbackJSON(rec.Gaps, "[]")
	return s.transaction(ctx, func(conn *sql.Conn) error {
		if err := activeLease(ctx, conn, turn); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx, `INSERT INTO run_tasks
			(run_id,task_id,family,return_mode,status,assessment,spec,result,gaps,recorded_at)
			VALUES (?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT (run_id,task_id) DO UPDATE SET
				status=excluded.status, assessment=excluded.assessment,
				result=excluded.result, gaps=excluded.gaps, recorded_at=excluded.recorded_at`,
			turn.RunID, rec.TaskID, rec.Family, rec.ReturnMode, rec.Status, rec.Assessment,
			string(spec), string(result), string(gaps), unixNow())
		if err != nil {
			return err
		}
		if _, err = conn.ExecContext(ctx, "DELETE FROM run_task_sources WHERE run_id=? AND task_id=?", turn.RunID, rec.TaskID); err != nil {
			return err
		}
		for _, src := range rec.Sources {
			origin := src.OriginRunID
			if origin == "" {
				origin = turn.RunID
			}
			_, err = conn.ExecContext(ctx, `INSERT INTO run_task_sources (run_id,task_id,source_id,origin_run_id)
				VALUES (?,?,?,?) ON CONFLICT DO NOTHING`, turn.RunID, rec.TaskID, src.SourceID, origin)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// RunTasks reads committed tasks and their source links for a run.
func (s *Store) RunTasks(ctx context.Context, runID string) ([]TaskRecord, error) {
	if present, err := s.hasTable(ctx, "run_tasks"); err != nil || !present {
		return nil, err
	}
	rows, err := s.read.QueryContext(ctx, `SELECT task_id,family,return_mode,status,assessment,spec,result,gaps
		FROM run_tasks WHERE run_id=? ORDER BY rowid`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tasks []TaskRecord
	for rows.Next() {
		var item TaskRecord
		var spec, result, gaps string
		if err = rows.Scan(&item.TaskID, &item.Family, &item.ReturnMode, &item.Status, &item.Assessment, &spec, &result, &gaps); err != nil {
			return nil, err
		}
		item.Spec, item.Result, item.Gaps = json.RawMessage(spec), json.RawMessage(result), json.RawMessage(gaps)
		tasks = append(tasks, item)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for i := range tasks {
		links, err := s.read.QueryContext(ctx, `SELECT source_id,origin_run_id FROM run_task_sources
			WHERE run_id=? AND task_id=? ORDER BY rowid`, runID, tasks[i].TaskID)
		if err != nil {
			return nil, err
		}
		for links.Next() {
			var ref TaskSourceRef
			if err = links.Scan(&ref.SourceID, &ref.OriginRunID); err != nil {
				links.Close()
				return nil, err
			}
			tasks[i].Sources = append(tasks[i].Sources, ref)
		}
		if err = links.Err(); err != nil {
			links.Close()
			return nil, err
		}
		links.Close()
	}
	return tasks, nil
}

func fallbackJSON(raw json.RawMessage, empty string) json.RawMessage {
	if len(raw) == 0 || !json.Valid(raw) {
		return json.RawMessage(empty)
	}
	compact, err := contract.JSON(raw)
	if err != nil {
		return json.RawMessage(empty)
	}
	return compact
}
