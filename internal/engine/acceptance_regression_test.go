package engine

import (
	"strings"
	"testing"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

func TestWorkerNoGrantIsNotPlanner(t *testing.T) {
	r := &investigation{}
	allow := r.taskVisibleLookup(TaskSpec{}, []string{"own"})
	if allow == nil || !allow("own") || allow("foreign") {
		t.Fatal("unrestricted worker")
	}
	for _, name := range []string{"calculate", "read_material", "read_investigation_turn"} {
		v, ok := r.localScoped(name, contract.Object{"source_id": "foreign"}, nil, allow)
		if !ok || v["code"] != "scope_denied" {
			t.Fatal(name, v)
		}
	}
}

func TestConflictingSummaryAndUnrelatedCoverage(t *testing.T) {
	clean, replaced := (&roleReconciler{}).VerifySummary("已查两条路径。frontend 在 09:01 为 139096 µs。仍需核对速率。")
	if !replaced || strings.Contains(clean, "139096") || !strings.Contains(clean, "仍需核对速率") {
		t.Fatal(clean)
	}
	task := func(anchor, status string) TaskResult {
		return TaskResult{Spec: TaskSpec{Targets: []TargetSpec{{ID: "target", AnchorServer: anchor}}}, TargetResults: []TargetResult{{TargetID: "target", Required: true, Server: "frontend", Metrics: []string{"request_rate"}, Status: status}}}
	}
	if _, missing := targetCoverageGaps([]TaskResult{task("", "covered"), task("frontend", "partial")}); !missing {
		t.Fatal("ordinary fetch masked incomplete peak comparison")
	}
}

func TestWrongPeakCitation(t *testing.T) {
	_, front, _, _ := loadRecordedCurvePair(t)
	target := TargetSpec{Question: "峰值和前一分钟", Server: "frontend", Metrics: []string{"request_rate"}, Granularity: "minute", Window: contract.Window{Start: 1795479360, End: 1795482960}}
	for _, tc := range []struct{ a, b, want string }{{"0", "1", "partial"}, {"43", "45", "partial"}, {"44", "45", "covered"}} {
		p := "/structuredContent/data/charts/3/series/0/points/"
		_, got, why := matchTargetEvidence(target, TaskSpec{}, []archive.Source{front}, []WorkerEvidence{{SourceID: front.ID, Pointer: p + tc.a + "/1"}, {SourceID: front.ID, Pointer: p + tc.b + "/1"}})
		if got != tc.want {
			t.Errorf("%s,%s got %s %s", tc.a, tc.b, got, why)
		}
	}
}

func TestTrimCountAndDirection(t *testing.T) {
	v := archive.CalcResult{RawCount: 61, FilteredCount: 58, ExcludedCount: 3, ExcludedHighest: 3}
	for _, q := range []string{"剔除最高一个点", "剔除最低三个点", "最慢的4个点去掉"} {
		if matchesTrim(q, v) {
			t.Fatal(q)
		}
	}
	if !matchesTrim("剔除最高三个点", v) {
		t.Fatal("correct exclusion rejected")
	}
}
func TestIntermediateMeanCannotClose(t *testing.T) {
	r := &investigation{input: contract.Input{"incident_text": "剔除最慢的三个分钟点，剩下的点平均是多少？较原来下降百分之几？"}, calculations: map[string]archive.CalcResult{"calc_1": {Operation: "avg"}}}
	r.card.CalculationRequired = true
	if !r.needsCalculation() {
		t.Fatal("one average satisfied multi-step request")
	}
}
