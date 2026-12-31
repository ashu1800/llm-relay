package fingerprint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
)

type fakeReference struct {
	builtAt string
	analyze func(outputs []lmfpd.Output, strict bool) (*lmfpd.Analysis, error)
	calls   int
	outputs []lmfpd.Output
	strict  bool
}

func (f *fakeReference) BuiltAt() string { return f.builtAt }

func (f *fakeReference) Analyze(outputs []lmfpd.Output, strict bool) (*lmfpd.Analysis, error) {
	f.calls++
	f.outputs = append([]lmfpd.Output(nil), outputs...)
	f.strict = strict
	if f.analyze != nil {
		return f.analyze(outputs, strict)
	}
	return &lmfpd.Analysis{Decision: "scored", UsedOutputs: 3, Diagnostics: diagnostics(true, true, true)}, nil
}

func newService(ref reference) *Service {
	return &Service{load: func(context.Context) (reference, error) { return ref, nil }}
}

func numberListReply(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = strconv.Itoa(i%355 + 1)
	}
	return strings.Join(parts, ", ")
}

func diagnostics(accepted ...bool) []lmfpd.Diagnostic {
	out := make([]lmfpd.Diagnostic, len(accepted))
	for i, ok := range accepted {
		out[i] = lmfpd.Diagnostic{Index: i, Accepted: ok, MinimumNumbers: 171}
	}
	return out
}

func TestRunScoredAndJSONShape(t *testing.T) {
	probs := []float64{0.6, 0.25, 0.1, 0.03, 0.015, 0.004, 0.001}
	results := make([]lmfpd.AnalysisResult, len(probs))
	for i, p := range probs {
		results[i] = lmfpd.AnalysisResult{
			Model:       fmt.Sprintf("model-%d", i+1),
			DisplayName: fmt.Sprintf("Model %d", i+1),
			Score:       3.5 - float64(i)*0.5,
			Probability: &p,
		}
	}
	ref := &fakeReference{builtAt: "2026-12-30T05:56:00.421Z", analyze: func([]lmfpd.Output, bool) (*lmfpd.Analysis, error) {
		return &lmfpd.Analysis{
			Decision:    "scored",
			UsedOutputs: 3,
			Diagnostics: diagnostics(true, true, true),
			Results:     results,
		}, nil
	}}
	svc := newService(ref)

	reply := "SECRET-REPLY-MARKER " + numberListReply(340)
	var prompts []string
	var active, maxActive atomic.Int32
	result, err := svc.Run(context.Background(), func(_ context.Context, prompt string) (string, error) {
		cur := active.Add(1)
		defer active.Add(-1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		prompts = append(prompts, prompt)
		return reply, nil
	})
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if maxActive.Load() != 1 {
		t.Fatalf("采样必须串行，最大并发 %d", maxActive.Load())
	}
	if len(prompts) != 3 || strings.TrimSpace(prompts[0]) == "" || strings.TrimSpace(prompts[1]) == "" ||
		strings.TrimSpace(prompts[2]) == "" || prompts[0] == prompts[1] || prompts[1] == prompts[2] {
		t.Fatalf("应生成 3 个互异的挑战: %q", prompts)
	}
	if ref.calls != 1 || ref.strict || len(ref.outputs) != 3 {
		t.Fatalf("Analyze 调用 %d 次，strict=%v，输出 %d 个", ref.calls, ref.strict, len(ref.outputs))
	}
	seen := map[int]bool{}
	for i, out := range ref.outputs {
		if out.Text != reply || out.ExpectedCount < 292 || out.ExpectedCount > 332 || seen[out.ExpectedCount] {
			t.Fatalf("输出 %d 异常: expected=%d text=%q", i, out.ExpectedCount, out.Text)
		}
		seen[out.ExpectedCount] = true
		sr := result.Samples[i]
		if sr.ExpectedCount != out.ExpectedCount || sr.ParsedNumbers != 340 || !sr.Accepted || sr.Error != "" {
			t.Fatalf("sample[%d]=%+v", i, sr)
		}
	}
	if result.ReferenceBuiltAt != ref.builtAt || result.Decision != "scored" || result.UsedSamples != 3 {
		t.Fatalf("结果元数据不符: %+v", result)
	}
	if len(result.Candidates) != maxCandidates {
		t.Fatalf("candidates 长度 %d，期望 %d", len(result.Candidates), maxCandidates)
	}
	for i, c := range result.Candidates {
		want := results[i]
		if c.Model != want.Model || c.DisplayName != want.DisplayName || c.Score != want.Score ||
			c.Probability == nil || *c.Probability != *want.Probability {
			t.Fatalf("candidate[%d]=%+v，期望 %+v", i, c, want)
		}
	}

	data, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	if strings.Contains(string(data), "SECRET-REPLY-MARKER") {
		t.Fatalf("JSON 泄露了回复原文: %s", data)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("反序列化失败: %v", err)
	}
	if len(decoded) != 5 {
		t.Fatalf("顶层字段 %v，期望 5 个", decoded)
	}
	for _, key := range []string{"reference_built_at", "decision", "used_samples", "samples", "candidates"} {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("JSON 缺少顶层字段 %s", key)
		}
	}
	for i, raw := range decoded["samples"].([]any) {
		if m := raw.(map[string]any); len(m) != 3 {
			t.Fatalf("sample[%d] 字段 %v，期望只有 expected_count/parsed_numbers/accepted", i, m)
		}
	}
	first := decoded["candidates"].([]any)[0].(map[string]any)
	if len(first) != 4 || first["model"] != "model-1" || first["display_name"] != "Model 1" ||
		first["score"] != 3.5 || first["probability"] != 0.6 {
		t.Fatalf("candidate[0] JSON=%v", first)
	}
}

func TestRunPartialAndInsufficientHint(t *testing.T) {
	ref := &fakeReference{builtAt: "build-partial", analyze: func(outputs []lmfpd.Output, _ bool) (*lmfpd.Analysis, error) {
		if len(outputs) != 3 || outputs[1].Text != "" || outputs[1].ExpectedCount == 0 {
			t.Fatalf("失败样本应传空文本并保留 expected_count: %+v", outputs)
		}
		return &lmfpd.Analysis{
			Decision:    "partial",
			UsedOutputs: 1,
			Diagnostics: diagnostics(true, false, false),
			Results: []lmfpd.AnalysisResult{
				{Model: "model-1", DisplayName: "Model 1", Score: 1.25},
				{Model: "model-2", DisplayName: "Model 2", Score: -0.75},
			},
		}, nil
	}}
	svc := newService(ref)
	call := 0
	result, err := svc.Run(context.Background(), func(context.Context, string) (string, error) {
		call++
		switch call {
		case 1:
			return numberListReply(340), nil
		case 2:
			return "", errors.New("上游返回 HTTP 500")
		default:
			return numberListReply(100), nil
		}
	})
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if result.Decision != "partial" || result.UsedSamples != 1 {
		t.Fatalf("decision=%q used_samples=%d", result.Decision, result.UsedSamples)
	}
	okSample, failed, short := result.Samples[0], result.Samples[1], result.Samples[2]
	if !okSample.Accepted || okSample.ParsedNumbers != 340 || okSample.Error != "" {
		t.Fatalf("成功样本 %+v", okSample)
	}
	if failed.Accepted || failed.ParsedNumbers != 0 || failed.Error != "上游返回 HTTP 500" {
		t.Fatalf("失败样本 %+v", failed)
	}
	if short.Accepted || short.ParsedNumbers != 100 || short.ExpectedCount == 0 ||
		!strings.Contains(short.Error, "100") || !strings.Contains(short.Error, "171") {
		t.Fatalf("数量不足样本 %+v，应提示有效数与最低要求", short)
	}
	if len(result.Candidates) != 2 || result.Candidates[0].Score != 1.25 || result.Candidates[1].Score != -0.75 {
		t.Fatalf("候选分数应为原始分: %+v", result.Candidates)
	}

	data, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	var decoded struct {
		Samples    []map[string]any `json:"samples"`
		Candidates []map[string]any `json:"candidates"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("反序列化失败: %v", err)
	}
	if _, ok := decoded.Samples[0]["error"]; ok {
		t.Fatalf("成功样本不应带 error 字段")
	}
	if decoded.Samples[1]["error"] != "上游返回 HTTP 500" {
		t.Fatalf("失败样本 error=%v", decoded.Samples[1]["error"])
	}
	for i, c := range decoded.Candidates {
		v, ok := c["probability"]
		if !ok || v != nil {
			t.Fatalf("候选 %d probability=%v（键存在=%v），期望 null", i, v, ok)
		}
	}
}

func TestRunEmptyCandidates(t *testing.T) {
	for _, decision := range []string{"not_model", "unscorable"} {
		t.Run(decision, func(t *testing.T) {
			ref := &fakeReference{builtAt: "build-" + decision, analyze: func([]lmfpd.Output, bool) (*lmfpd.Analysis, error) {
				return &lmfpd.Analysis{
					Decision:    decision,
					UsedOutputs: 3,
					Diagnostics: diagnostics(true, true, true),
				}, nil
			}}
			result, err := newService(ref).Run(context.Background(), func(context.Context, string) (string, error) {
				return numberListReply(340), nil
			})
			if err != nil {
				t.Fatalf("Run 失败: %v", err)
			}
			if result.Decision != decision || result.UsedSamples != 3 || result.Candidates == nil || len(result.Candidates) != 0 {
				t.Fatalf("结果不符: %+v", result)
			}
			data, err := json.Marshal(result)
			if err != nil {
				t.Fatalf("序列化失败: %v", err)
			}
			if !strings.Contains(string(data), `"candidates":[]`) {
				t.Fatalf("JSON 应输出 candidates:[]，实际 %s", data)
			}
		})
	}
}

func TestRunSampleTimeoutAllowsPartial(t *testing.T) {
	ref := &fakeReference{builtAt: "build-timeout", analyze: func(outputs []lmfpd.Output, _ bool) (*lmfpd.Analysis, error) {
		if outputs[0].Text != "" {
			t.Fatalf("超时样本应传空文本，实际 %q", outputs[0].Text)
		}
		return &lmfpd.Analysis{
			Decision:    "partial",
			UsedOutputs: 2,
			Diagnostics: diagnostics(false, true, true),
			Results:     []lmfpd.AnalysisResult{{Model: "model-1", DisplayName: "Model 1", Score: 0.5}},
		}, nil
	}}
	svc := newService(ref)
	svc.sampleTimeout = 40 * time.Millisecond
	call := 0
	result, err := svc.Run(context.Background(), func(ctx context.Context, _ string) (string, error) {
		call++
		if call == 1 {
			if _, ok := ctx.Deadline(); !ok {
				t.Error("样本回调 ctx 应带超时 deadline")
			}
			<-ctx.Done()
			return "", ctx.Err()
		}
		return numberListReply(340), nil
	})
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if result.Decision != "partial" || result.UsedSamples != 2 {
		t.Fatalf("decision=%q used_samples=%d", result.Decision, result.UsedSamples)
	}
	if first := result.Samples[0]; first.Accepted || first.ParsedNumbers != 0 || first.Error != "采样超时" {
		t.Fatalf("超时样本 %+v", first)
	}
	if !result.Samples[1].Accepted || !result.Samples[2].Accepted {
		t.Fatalf("后续样本应继续并成功: %+v", result.Samples)
	}
}

func TestRunParentContext(t *testing.T) {
	t.Run("已取消不加载不采样", func(t *testing.T) {
		var loads, samples atomic.Int32
		svc := &Service{load: func(context.Context) (reference, error) {
			loads.Add(1)
			return &fakeReference{}, nil
		}}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := svc.Run(ctx, func(context.Context, string) (string, error) {
			samples.Add(1)
			return numberListReply(340), nil
		})
		if !errors.Is(err, context.Canceled) || loads.Load() != 0 || samples.Load() != 0 {
			t.Fatalf("err=%v loads=%d samples=%d", err, loads.Load(), samples.Load())
		}
	})

	t.Run("采样中取消立即停止", func(t *testing.T) {
		ref := &fakeReference{builtAt: "build-cancel"}
		ctx, cancel := context.WithCancel(context.Background())
		started := make(chan struct{})
		var samples atomic.Int32
		done := make(chan error, 1)
		go func() {
			_, err := newService(ref).Run(ctx, func(ctx context.Context, _ string) (string, error) {
				samples.Add(1)
				close(started)
				<-ctx.Done()
				return "", ctx.Err()
			})
			done <- err
		}()
		<-started
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err=%v，期望 context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("父 ctx 取消后 Run 未及时返回")
		}
		if samples.Load() != 1 || ref.calls != 0 {
			t.Fatalf("取消后不应继续采样或评分: samples=%d analyzes=%d", samples.Load(), ref.calls)
		}
	})

	t.Run("父ctx到期返回DeadlineExceeded", func(t *testing.T) {
		ref := &fakeReference{builtAt: "build-deadline"}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		var samples atomic.Int32
		_, err := newService(ref).Run(ctx, func(ctx context.Context, _ string) (string, error) {
			samples.Add(1)
			<-ctx.Done()
			return "", ctx.Err()
		})
		if !errors.Is(err, context.DeadlineExceeded) || samples.Load() != 1 || ref.calls != 0 {
			t.Fatalf("err=%v samples=%d analyzes=%d", err, samples.Load(), ref.calls)
		}
	})

	t.Run("评分返回后也检查上下文", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		ref := &fakeReference{builtAt: "build-after-analyze", analyze: func([]lmfpd.Output, bool) (*lmfpd.Analysis, error) {
			cancel()
			return &lmfpd.Analysis{Decision: "scored", UsedOutputs: 3}, nil
		}}
		result, err := newService(ref).Run(ctx, func(context.Context, string) (string, error) {
			return numberListReply(340), nil
		})
		if !errors.Is(err, context.Canceled) || result != nil {
			t.Fatalf("result=%+v err=%v，期望 context.Canceled 且无结果", result, err)
		}
	})
}

func TestRunBusy(t *testing.T) {
	ref := &fakeReference{builtAt: "build-busy"}
	var loads atomic.Int32
	svc := &Service{load: func(context.Context) (reference, error) {
		loads.Add(1)
		return ref, nil
	}}
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	sample := func(_ context.Context, _ string) (string, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return numberListReply(340), nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := svc.Run(context.Background(), sample)
		done <- err
	}()
	<-started
	if _, err := svc.Run(context.Background(), sample); !errors.Is(err, ErrBusy) || loads.Load() != 1 {
		t.Fatalf("并发第二轮 err=%v loads=%d，期望 ErrBusy 且不加载", err, loads.Load())
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("第一轮失败: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("第一轮未完成")
	}
	if _, err := svc.Run(context.Background(), func(context.Context, string) (string, error) {
		return numberListReply(340), nil
	}); err != nil || loads.Load() != 2 {
		t.Fatalf("结束后新一轮 err=%v loads=%d", err, loads.Load())
	}
}

func TestRunReferenceUnavailable(t *testing.T) {
	t.Run("加载报错不采样", func(t *testing.T) {
		var samples atomic.Int32
		svc := &Service{load: func(context.Context) (reference, error) { return nil, errors.New("network down") }}
		_, err := svc.Run(context.Background(), func(context.Context, string) (string, error) {
			samples.Add(1)
			return numberListReply(340), nil
		})
		if !errors.Is(err, ErrReferenceUnavailable) || samples.Load() != 0 {
			t.Fatalf("err=%v samples=%d", err, samples.Load())
		}
	})

	t.Run("加载预算耗尽", func(t *testing.T) {
		var samples atomic.Int32
		svc := &Service{loadTimeout: 30 * time.Millisecond, load: func(ctx context.Context) (reference, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		start := time.Now()
		_, err := svc.Run(context.Background(), func(context.Context, string) (string, error) {
			samples.Add(1)
			return numberListReply(340), nil
		})
		if !errors.Is(err, ErrReferenceUnavailable) || samples.Load() != 0 || time.Since(start) > 2*time.Second {
			t.Fatalf("err=%v samples=%d elapsed=%v", err, samples.Load(), time.Since(start))
		}
	})

	t.Run("父ctx取消优先于参考库错误", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		svc := &Service{load: func(ctx context.Context) (reference, error) {
			cancel()
			return nil, ctx.Err()
		}}
		_, err := svc.Run(ctx, func(context.Context, string) (string, error) {
			t.Error("不应采样")
			return "", nil
		})
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrReferenceUnavailable) {
			t.Fatalf("err=%v，期望 context.Canceled 且非 ErrReferenceUnavailable", err)
		}
	})
}

func TestRunAnalyzeErrorPropagates(t *testing.T) {
	ref := &fakeReference{analyze: func([]lmfpd.Output, bool) (*lmfpd.Analysis, error) {
		return nil, errors.New("Scoring failed.")
	}}
	var samples atomic.Int32
	result, err := newService(ref).Run(context.Background(), func(context.Context, string) (string, error) {
		samples.Add(1)
		return numberListReply(340), nil
	})
	if err == nil || errors.Is(err, ErrBusy) || errors.Is(err, ErrReferenceUnavailable) || result != nil || samples.Load() != 3 {
		t.Fatalf("result=%+v err=%v samples=%d", result, err, samples.Load())
	}
}
