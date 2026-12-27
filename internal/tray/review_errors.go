package tray

import (
	"strconv"
	"strings"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
)

// Summarize failures in the user's language. The exact service diagnostic
// remains available on the corresponding attempt in the timeline.
func (a *App) failureText(at *engine.AttemptView) string {
	if at == nil {
		return ""
	}
	k := "failure." + failureKey(at)
	if _, ok := catalog[k]; ok {
		return a.T(k)
	}
	return firstLine(at.Error)
}

// Older daemons stored provider quota errors and reasoning-only completions
// as transient failures. Preserve the original diagnostic in the timeline.
func failureKey(at *engine.AttemptView) string {
	if at == nil {
		return ""
	}
	switch at.ErrorClass {
	case policy.ErrClassProviderTransient, policy.ErrClassProviderRejected, policy.ErrClassIncompleteRetry, policy.ErrClassInternal, "":
		message := strings.ToLower(at.Error)
		switch {
		case legacyProviderQuota(message):
			return "provider_quota"
		case strings.Contains(message, "whole output spent on reasoning"):
			return "reasoning_limit"
		case strings.Contains(message, "final reply was cut off at the output length limit"):
			return "output_limit"
		case strings.Contains(message, "reached turn limit"), strings.Contains(message, "reached the turn limit"):
			return "turn_limit"
		}
	}
	return string(at.ErrorClass)
}

// Sanitization folds errors.Join into one line. In reviewer aggregates,
// split at the provider's diagnostic prefix so each status owns its body.
// An upstream HTTP status mentioned inside a 5xx is not a new response.
func legacyProviderQuota(message string) bool {
	prefix, response, ok := strings.Cut(message, "http ")
	if !ok {
		return false
	}
	if strings.Contains(prefix, "every reviewer failed:") || strings.Contains(prefix, "incomplete review (") {
		for part := range strings.SplitSeq(response, " model api returned http ") {
			if legacyQuotaResponse(part) {
				return true
			}
		}
		return false
	}
	return legacyQuotaResponse(response)
}

func legacyQuotaResponse(response string) bool {
	status, body, ok := strings.Cut(response, ":")
	if !ok {
		return false
	}
	code, err := strconv.Atoi(status)
	if err != nil {
		return false
	}
	body = strings.TrimSpace(body)
	// A truncated usage_limit_reached can lose its per-minute qualifier.
	// Only an unambiguous billing code can override the saved class here.
	if strings.HasSuffix(body, "...") {
		body, _, ok = strings.Cut(body, ":")
		if !ok || strings.Contains(body, " ") || strings.Contains(body, "usage_limit_reached") {
			return false
		}
	}
	return (&llm.HTTPError{StatusCode: code, Body: body}).IsQuotaExhausted()
}

func modelFailure(at *engine.AttemptView) bool {
	if at == nil {
		return false
	}
	switch failureKey(at) {
	case string(policy.ErrClassProviderStreamBreaker), string(policy.ErrClassProviderRejected), string(policy.ErrClassProviderQuota),
		string(policy.ErrClassProviderTransient), "reasoning_limit", "output_limit":
		return true
	}
	return false
}

func init() {
	register(map[string]msg{
		"failure.reasoning_limit":         {"模型用完了输出额度，只返回了推理过程。请降低推理强度或换用其他模型。", "The model spent its output limit on reasoning and returned no answer. Try less reasoning or another model.", "出力上限まで推論が続き、回答がありません。推論強度を下げるか、別のモデルを選択してください。"},
		"failure.output_limit":            {"模型的最终答复被截断，无法读取完整结果。请缩小审查范围或更换模型。", "The model's final answer was cut short. Review a smaller change or choose another model.", "最終回答が途中で切れました。レビュー範囲を絞るか、別のモデルを選択してください。"},
		"failure.turn_limit":              {"达到审查轮次上限，部分检查未完成。请缩小审查范围。", "The review reached its turn limit with checks unfinished. Try a smaller scope.", "レビューのターン上限に達し、未完了の確認があります。対象を絞ってください。"},
		"brief.reasoning_limit":           {"推理耗尽输出额度", "No answer after reasoning", "推論で出力上限に到達"},
		"brief.output_limit":              {"答复被截断", "Answer truncated", "回答が途中で終了"},
		"brief.turn_limit":                {"达到轮次上限", "Turn limit reached", "ターン上限"},
		"brief.provider_quota":            {"模型额度已用完", "Provider quota exhausted", "モデルの上限に到達"},
		"brief.timeout":                   {"审查超时", "Timed out", "タイムアウト"},
		"brief.provider_transient":        {"模型服务暂不可用", "Provider unavailable", "モデルに接続できません"},
		"brief.provider_stream_breaker":   {"模型连续断流", "Repeated stream failures", "応答の中断が連続"},
		"brief.incomplete_retry":          {"部分方向未完成", "Incomplete review", "レビュー未完了"},
		"failure.pr_unverified":           {"审查时未能核实 PR 状态。", "Could not verify the PR state during review.", "レビュー時に PR の状態を確認できませんでした。"},
		"failure.provider_transient":      {"模型服务暂时不可用（网络或限流），通常重试即可。", "The model service is temporarily unavailable (network or rate limit). Retrying usually works.", "モデルサービスが一時的に利用できません（ネットワークまたはレート制限）。通常は再試行で解決します。"},
		"failure.provider_stream_breaker": {"模型流连续返回空响应或中断，已触发熔断以防持续重试，可更换模型或稍后重试。", "The model stream repeatedly returned empty or truncated responses and tripped the breaker. Switch models or retry later.", "モデルストリームで空応答または途中切断が連続したためサーキットブレーカーが作動しました。モデルを切り替えるか、後で再試行してください。"},
		"failure.github_transient":        {"GitHub 暂时不可用或限流，通常重试即可。", "GitHub is temporarily unavailable or rate limited. Retrying usually works.", "GitHub が一時的に利用できないかレート制限中です。通常は再試行で解決します。"},
		"failure.incomplete_retry":        {"部分审查方向未完成，请核对重试状态。", "Some review tasks did not finish. Check the retry status.", "一部のレビューが完了しませんでした。再試行の状態を確認してください。"},
		"failure.provider_rejected":       {"模型服务拒绝了请求，常见原因是 API Key、模型名或额度有误。", "The model service rejected the request. The API key, model name, or quota is often the cause.", "モデルサービスがリクエストを拒否しました。API キー、モデル名、またはクォータの誤りがよくある原因です。"},
		"failure.timeout":                 {"审查超过了时间上限，没有产出意见。可以重试，或调长时限、换更轻的强度。", "The review exceeded its time limit and produced no findings. Retry, lengthen the timeout, or use a lighter intensity.", "レビューが時間上限を超え、指摘を生成できませんでした。再試行するか、制限時間を延ばすか、より軽い強度にしてください。"},
		"failure.refused":                 {"当前无法执行该审查请求（例如 PR 已关闭、无仓库权限或参数无效）。", "This review request cannot run (for example, the PR is closed, repository access is blocked, or options are invalid).", "このレビュー要求を実行できません（PR がクローズ済み、権限不足、または設定が無効です）。"},
		"failure.canceled":                {"审查已取消。", "The review was canceled.", "レビューはキャンセルされました。"},
		"failure.internal":                {"Margo 内部出错。可以重试，反复出现请查看日志。", "Margo hit an internal error. Retry, and check the logs if it keeps happening.", "Margo の内部エラーです。再試行でき、繰り返す場合はログを確認してください。"},
		"failure.too_large":               {"审查范围超过行数上限，本次自动审查已跳过。", "The review scope exceeds the line limit, so this automatic review was skipped.", "レビュー範囲が行数上限を超えたため、この自動レビューはスキップされました。"},
		"failure.provider_quota":          {"模型服务额度已用完，可更换模型或等待额度恢复。", "Provider quota exhausted. Switch models or wait for the quota to reset.", "プロバイダーの上限に達しました。モデルを切り替えるか、上限のリセットを待ってください。"},
		"failure.models":                  {"模型设置", "Models", "モデル設定"},
	})
}
