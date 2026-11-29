package application

// logschema_test.go 守护日志事件契约（docs/logging-events.json）的结构一致性：
// 事件名唯一、level/type/plane 取值合法、emitter 文件真实存在、五问事实链与
// freetier 三态齐备、job_id 关联纪律（job_id_source 与字段声明一致）。
// JSON 是唯一权威契约；字段语义与 emitter 符号名靠 review 维护。

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

type logField struct {
	Type     string `json:"type"`
	Required bool   `json:"required"`
	Semantic string `json:"semantic"`
}

type logEvent struct {
	Name        string              `json:"name"`
	Plane       string              `json:"plane"`
	Level       string              `json:"level"`
	Fact        string              `json:"fact"`
	Emitter     string              `json:"emitter"`
	Fields      map[string]logField `json:"fields"`
	JobIDSource string              `json:"job_id_source"`
}

type logContract struct {
	Version string         `json:"version"`
	Levels  []string       `json:"levels"`
	Types   []string       `json:"types"`
	Planes  map[string]any `json:"planes"`
	Events  []logEvent     `json:"events"`
}

// expandBraces expands one "{a,b}" group in a path spec into its variants
// ("dir/{a,b}.go" -> "dir/a.go", "dir/b.go"); a plain path returns as-is.
func expandBraces(spec string) []string {
	open := strings.Index(spec, "{")
	close := strings.Index(spec, "}")
	if open < 0 || close < open {
		return []string{spec}
	}
	head, body, tail := spec[:open], spec[open+1:close], spec[close+1:]
	out := make([]string, 0, strings.Count(body, ",")+1)
	for _, alt := range strings.Split(body, ",") {
		out = append(out, expandBraces(head+alt+tail)...)
	}
	return out
}

func loadContract(t *testing.T) logContract {
	t.Helper()
	raw, err := os.ReadFile("../../docs/logging-events.json")
	if err != nil {
		t.Fatalf("read contract: %v", err)
	}
	var c logContract
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("parse contract: %v", err)
	}
	if c.Version == "" || len(c.Events) == 0 || len(c.Planes) == 0 {
		t.Fatal("contract missing version/planes/events")
	}
	return c
}

func TestLogSchema(t *testing.T) {
	c := loadContract(t)

	levelOK := map[string]bool{}
	for _, l := range c.Levels {
		levelOK[l] = true
	}
	typeOK := map[string]bool{}
	for _, tp := range c.Types {
		typeOK[tp] = true
	}
	planeOK := map[string]bool{}
	for p := range c.Planes {
		planeOK[p] = true
	}

	seen := map[string]bool{}
	for _, e := range c.Events {
		if seen[e.Name] {
			t.Errorf("duplicate event %q", e.Name)
		}
		seen[e.Name] = true
		if !levelOK[e.Level] {
			t.Errorf("%s: unknown level %q", e.Name, e.Level)
		}
		if !planeOK[e.Plane] {
			t.Errorf("%s: unknown plane %q", e.Name, e.Plane)
		}
		if e.Fact == "" {
			t.Errorf("%s: empty fact", e.Name)
		}

		// emitter = "<file path> <symbol>"，文件必须真实存在（路径段支持
		// {a,b} 花括号展开，与符号段的既有约定一致）
		spec, _, ok := strings.Cut(e.Emitter, " ")
		if !ok {
			t.Errorf("%s: emitter should be \"<file> <symbol>\", got %q", e.Name, e.Emitter)
		} else {
			for _, path := range expandBraces(spec) {
				if _, err := os.Stat("../../" + path); err != nil {
					t.Errorf("%s: emitter file missing: %s", e.Name, path)
				}
			}
		}

		for fn, f := range e.Fields {
			if !typeOK[f.Type] {
				t.Errorf("%s.%s: unknown type %q", e.Name, fn, f.Type)
			}
			// 条件字段必须写明触发条件（非空校验，条件语义靠 review）
			if !f.Required && f.Semantic == "" {
				t.Errorf("%s.%s: optional field needs a semantic", e.Name, fn)
			}
		}

		// job_id 关联纪律：explicit ⇒ 字段声明 job_id；implicit/none ⇒ 不声明。
		// job 平面必须声明 job_id_source（job_id 经 withJobLogger 隐式附加，
		// 唯一例外是 worker context 之外的 explicit 事件）。
		_, declares := e.Fields["job_id"]
		switch {
		case e.Plane == "job":
			switch e.JobIDSource {
			case "explicit":
				if !declares {
					t.Errorf("%s: job_id_source=explicit but job_id not declared", e.Name)
				}
			case "implicit", "none":
				if declares {
					t.Errorf("%s: job_id_source=%s must not declare job_id", e.Name, e.JobIDSource)
				}
			default:
				t.Errorf("%s: job-plane event must declare job_id_source (explicit/implicit/none), got %q", e.Name, e.JobIDSource)
			}
		case declares && e.JobIDSource != "explicit":
			t.Errorf("%s: declares job_id but job_id_source=%q", e.Name, e.JobIDSource)
		}
	}

	// 五问事实链：一次提问从接受到交付的关键节点缺一不可
	for _, n := range []string{
		"job accepted", "job started",
		"api attempt started", "api attempt failed",
		"job result ready", "job failed", "result sent",
		"model failover", "model unavailable, starting from best candidate",
	} {
		if !seen[n] {
			t.Errorf("five-question chain missing %q", n)
		}
	}

	// freetier 三态齐备
	for _, n := range []string{
		"freetier activation submitted", "freetier activation confirmed", "freetier activation failed",
	} {
		if !seen[n] {
			t.Errorf("freetier tri-state missing %q", n)
		}
	}

	// request done 的 job_id 是条件字段：不是每个请求都处理过任务
	for _, e := range c.Events {
		if e.Name == "request done" {
			if f, ok := e.Fields["job_id"]; !ok || f.Required {
				t.Errorf("request done.job_id must exist and be optional (required=false)")
			}
		}
	}
}
