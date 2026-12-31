// Package fingerprint 对指定模型做一轮数字指纹采样，并用官方 SDK 的参考库打分。
//
// 上游调用由调用方通过 sample 回调注入，以便走本项目的渠道/凭据/代理链路；
// 这里只借用 SDK 的参考库加载、挑战生成、数字解析与评分。
package fingerprint

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
)

const (
	// challengeCount 固定一轮三题：SDK 的完整评分要求 3 个有效样本。
	challengeCount = 3
	// defaultLoadTimeout 参考库加载预算；未命中缓存时 SDK 需要联网下载。
	defaultLoadTimeout = 45 * time.Second
	// defaultSampleTimeout 单个样本的等待上限，超时只记该样本失败并继续。
	defaultSampleTimeout = 60 * time.Second
	// maxCandidates 返回给界面的候选模型数。
	maxCandidates = 5
)

// ErrBusy 表示同一 Service 已有一轮指纹检测在运行。
var ErrBusy = errors.New("fingerprint: 已有指纹检测正在运行")

// ErrReferenceUnavailable 表示参考库加载失败或超时；此时不会发起任何采样。
var ErrReferenceUnavailable = errors.New("fingerprint: 参考库不可用")

// reference 是评分所需的最小 SDK 能力集，*lmfpd.Detector 满足它。
// 抽成接口只为离线测试能注入可控的评分结果；生产路径始终是真实 Detector。
type reference interface {
	BuiltAt() string
	Analyze(outputs []lmfpd.Output, strict bool) (*lmfpd.Analysis, error)
}

// SampleResult 是单个样本的解析与接受情况，不含回复正文。
type SampleResult struct {
	ExpectedCount int    `json:"expected_count"`
	ParsedNumbers int    `json:"parsed_numbers"`
	Accepted      bool   `json:"accepted"`
	Error         string `json:"error,omitempty"`
}

// Candidate 是一个候选模型。Score 是 SDK 的原始排序分（不是概率）；
// Probability 是参考库内的闭集校准概率（0..1），无校准时为 null。
type Candidate struct {
	Model       string   `json:"model"`
	DisplayName string   `json:"display_name"`
	Score       float64  `json:"score"`
	Probability *float64 `json:"probability"`
}

// Result 是一轮指纹检测的结果，不含回复原文或密钥。
type Result struct {
	ReferenceBuiltAt string         `json:"reference_built_at"`
	Decision         string         `json:"decision"`
	UsedSamples      int            `json:"used_samples"`
	Samples          []SampleResult `json:"samples"`
	Candidates       []Candidate    `json:"candidates"`
}

// Service 是数字指纹检测服务，零值即可使用。
// 同一 Service 同一时刻只允许一轮检测（ErrBusy）；应通过指针使用。
type Service struct {
	mu sync.Mutex

	// 以下字段仅测试注入用，生产留零值即走 SDK 默认行为。
	load          func(context.Context) (reference, error)
	loadTimeout   time.Duration
	sampleTimeout time.Duration
}

// Run 执行一轮指纹检测：加载参考库快照 → 生成 3 个挑战 → 按顺序逐个采样
// → 用 SDK 的 Analyze(outputs, false) 评分。
//
// 单个样本失败（含 60 秒超时）会记录到对应样本并继续，允许剩余样本给出
// partial 评分；父 ctx 取消或到期时立即停止并返回 ctx.Err()；参考库加载
// 失败时不采样，返回包装了 ErrReferenceUnavailable 的错误。
func (s *Service) Run(ctx context.Context, sample func(context.Context, string) (string, error)) (*Result, error) {
	if sample == nil {
		return nil, errors.New("fingerprint: sample 回调为空")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !s.mu.TryLock() {
		return nil, ErrBusy
	}
	defer s.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// 每轮加载一次参考库并固定为这一轮的快照，保证 BuiltAt 与评分同源。
	ref, err := s.loadReference(ctx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("%w: %v", ErrReferenceUnavailable, err)
	}
	if ref == nil {
		return nil, fmt.Errorf("%w: 参考库为空", ErrReferenceUnavailable)
	}

	challenges, err := lmfpd.GenerateChallenges(challengeCount)
	if err != nil {
		return nil, fmt.Errorf("fingerprint: 生成挑战失败: %w", err)
	}
	if len(challenges) != challengeCount {
		return nil, fmt.Errorf("fingerprint: 挑战数量异常: 期望 %d，实际 %d", challengeCount, len(challenges))
	}

	samples := make([]SampleResult, challengeCount)
	outputs := make([]lmfpd.Output, challengeCount)
	for i, challenge := range challenges {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		text, sampleErr := s.sampleOnce(ctx, sample, challenge.Prompt)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		samples[i].ExpectedCount = challenge.ExpectedCount
		if sampleErr != nil {
			samples[i].Error = sampleErr.Error()
			outputs[i] = lmfpd.Output{ExpectedCount: challenge.ExpectedCount}
			continue
		}
		samples[i].ParsedNumbers = len(lmfpd.ParseNumbers(text))
		outputs[i] = lmfpd.Output{Text: text, ExpectedCount: challenge.ExpectedCount}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	analysis, err := ref.Analyze(outputs, false)
	if err != nil {
		return nil, fmt.Errorf("fingerprint: 评分失败: %w", err)
	}
	if analysis == nil {
		return nil, errors.New("fingerprint: 评分结果为空")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	result := &Result{
		ReferenceBuiltAt: ref.BuiltAt(),
		Decision:         analysis.Decision,
		UsedSamples:      analysis.UsedOutputs,
		Samples:          samples,
		Candidates:       make([]Candidate, 0, min(maxCandidates, len(analysis.Results))),
	}
	for i := range samples {
		if i >= len(analysis.Diagnostics) {
			samples[i].Accepted = false
			if samples[i].Error == "" {
				samples[i].Error = "评分未返回该样本的诊断信息"
			}
			continue
		}
		diag := analysis.Diagnostics[i]
		samples[i].Accepted = diag.Accepted
		if !diag.Accepted && samples[i].Error == "" {
			samples[i].Error = fmt.Sprintf("有效数字 %d 个，最低要求 %d 个",
				samples[i].ParsedNumbers, diag.MinimumNumbers)
		}
	}
	for i, r := range analysis.Results {
		if i >= maxCandidates {
			break
		}
		c := Candidate{Model: r.Model, DisplayName: r.DisplayName, Score: r.Score}
		if r.Probability != nil {
			p := *r.Probability
			c.Probability = &p
		}
		result.Candidates = append(result.Candidates, c)
	}
	return result, nil
}

// loadReference 按次加载 SDK 的默认缓存参考库，并套上加载预算。
func (s *Service) loadReference(parent context.Context) (reference, error) {
	timeout := s.loadTimeout
	if timeout <= 0 {
		timeout = defaultLoadTimeout
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	if s.load != nil {
		return s.load(ctx)
	}
	detector, err := lmfpd.Load(ctx, lmfpd.LoadOptions{})
	if err != nil {
		return nil, err
	}
	if detector == nil {
		return nil, errors.New("lmfpd.Load 返回空参考库")
	}
	return detector, nil
}

// sampleOnce 用独立的 60 秒预算调用一次 sample 回调。
func (s *Service) sampleOnce(parent context.Context, sample func(context.Context, string) (string, error), prompt string) (string, error) {
	timeout := s.sampleTimeout
	if timeout <= 0 {
		timeout = defaultSampleTimeout
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	text, err := sample(ctx, prompt)
	if parent.Err() != nil {
		return "", parent.Err()
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", errors.New("采样超时")
		}
		return "", err
	}
	return text, nil
}
