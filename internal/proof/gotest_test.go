package proof

import (
	"strings"
	"testing"
)

const sampleStream = `{"Action":"start","Package":"counterfoil/internal/kernel"}
{"Action":"run","Package":"counterfoil/internal/kernel","Test":"TestA3JoinerPendingOpensCaseOnce"}
{"Action":"output","Package":"counterfoil/internal/kernel","Test":"TestA3JoinerPendingOpensCaseOnce","Output":"=== RUN   TestA3JoinerPendingOpensCaseOnce\n"}
{"Action":"output","Package":"counterfoil/internal/kernel","Test":"TestA3JoinerPendingOpensCaseOnce","Output":"    testenv_test.go:60: cfoil-evidence receipts=12 intents=COMMITTED:2 in_doubt_open=0\n"}
{"Action":"output","Package":"counterfoil/internal/kernel","Test":"TestA3JoinerPendingOpensCaseOnce","Output":"    testenv_test.go:60: cfoil-evidence receipts=30 intents=COMMITTED:3,IN_DOUBT:1 in_doubt_open=1\n"}
{"Action":"pass","Package":"counterfoil/internal/kernel","Test":"TestA3JoinerPendingOpensCaseOnce","Elapsed":0.12}
{"Action":"run","Package":"counterfoil/internal/kernel","Test":"TestD4AmountChangedAfterApprovalRefused"}
{"Action":"fail","Package":"counterfoil/internal/kernel","Test":"TestD4AmountChangedAfterApprovalRefused","Elapsed":0.3}
{"Action":"run","Package":"counterfoil/internal/kernel","Test":"TestD4AmountChangedAfterApprovalRefused/sub"}
{"Action":"pass","Package":"counterfoil/internal/kernel","Test":"TestD4AmountChangedAfterApprovalRefused/sub","Elapsed":0.1}
not json: a build line
{"Action":"skip","Package":"counterfoil/internal/adapters/spikes","Test":"TestSpike","Elapsed":0}
{"Action":"pass","Package":"counterfoil/internal/kernel","Elapsed":4.2}
`

func TestParseEvents(t *testing.T) {
	res, err := ParseEvents(strings.NewReader(sampleStream))
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 3 {
		t.Fatalf("results = %d, want 3 (subtests fold into their parent)", len(res))
	}
	a3 := res[Key("counterfoil/internal/kernel", "TestA3JoinerPendingOpensCaseOnce")]
	if a3 == nil || a3.Status != StatusPass || len(a3.Output) != 3 {
		t.Fatalf("A3 = %+v", a3)
	}
	d4 := res[Key("counterfoil/internal/kernel", "TestD4AmountChangedAfterApprovalRefused")]
	if d4 == nil || d4.Status != StatusFail {
		t.Fatalf("a subtest's pass must not hide its parent's failure: %+v", d4)
	}
	if sk := res[Key("counterfoil/internal/adapters/spikes", "TestSpike")]; sk == nil || sk.Status != StatusSkip {
		t.Fatalf("skip = %+v", sk)
	}
}

func TestMarkers(t *testing.T) {
	out := []string{
		"=== RUN   TestX\n",
		"    testenv_test.go:60: cfoil-evidence receipts=12 intents=COMMITTED:2 in_doubt_open=0\n",
		"    x_test.go:9: cfoil-fault adapter=zoho_desk mode=drop_reply_after_send runs=20 duplicates=0\n",
		"    x_test.go:9: cfoil-evidencex receipts=1\n",
	}
	ms := Markers(out, "cfoil-evidence")
	if len(ms) != 1 || ms[0]["receipts"] != "12" || ms[0]["intents"] != "COMMITTED:2" {
		t.Fatalf("markers = %v", ms)
	}
	fs := Markers(out, "cfoil-fault")
	if len(fs) != 1 || fs[0]["adapter"] != "zoho_desk" || fs[0]["duplicates"] != "0" {
		t.Fatalf("fault markers = %v", fs)
	}
}

func TestMarkerValuesAreEscaped(t *testing.T) {
	line := MarkerLine("cfoil-metric", map[string]string{"journey": "A", "method": "steps done / steps, from receipts"})
	ms := Markers([]string{"    m_test.go:1: " + line + "\n"}, "cfoil-metric")
	if len(ms) != 1 || ms[0]["method"] != "steps done / steps, from receipts" || ms[0]["journey"] != "A" {
		t.Fatalf("round trip: %q -> %v", line, ms)
	}
}

func TestChildEnvDropsSecrets(t *testing.T) {
	env := childEnv([]string{"PATH=/bin", "CFOIL_AI_API_KEY=k", "ANTHROPIC_API_KEY=k", "CFOIL_SPIKE=1", "GOFLAGS=-v", "HOME=/h"})
	got := strings.Join(env, " ")
	if strings.Contains(got, "CFOIL_") || strings.Contains(got, "ANTHROPIC_") || strings.Contains(got, "GOFLAGS=-v") {
		t.Fatalf("child env keeps keys or flags: %v", env)
	}
	if !strings.Contains(got, "PATH=/bin") || !strings.Contains(got, "HOME=/h") {
		t.Fatalf("child env lost PATH or HOME: %v", env)
	}
}
