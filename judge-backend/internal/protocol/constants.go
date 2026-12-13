package protocol

import (
	"encoding/json"
	"time"
)

const (
	// DefaultPollAfterMS 提交受理及非终态轮询建议间隔（毫秒，对应 §6.1）。
	DefaultPollAfterMS = 2000

	// MaxSourceCodeBytes 单次提交源码 UTF-8 字节长度上限（64 KiB，对应 §4.8.1、§5.3.11、§8.2）。
	MaxSourceCodeBytes = 65536

	// MinSubmitInterval 单用户两次连续提交的最短间隔（对应 NFR-02、§4.8.6、§8.2）。
	MinSubmitInterval = 2 * time.Second

	// MaxUserPendingSubmissions 单用户允许同时处于非终态（QUEUED/RUNNING/RETRY_WAIT）的最大提交数（对应 NFR-02、§4.8.6）。
	MaxUserPendingSubmissions = 3

	// MaxPaperItems 单张试卷允许配置的最大题目数量（对应 §5.3.7）。
	MaxPaperItems = 20

	// MaxPaperTotalScoreCents 单张试卷总分上限（10000.00 分 = 1,000,000 分，对齐 exam_record.chk_record_score，ISSUE-006）。
	MaxPaperTotalScoreCents = 1000000

	// MaxExamDuration 单场考试允许的最大时长（8 小时，对应 §5.3.8）。
	MaxExamDuration = 8 * time.Hour

	// MaxCompileLogBytes 编译日志持久化上限（留足余量低于 MySQL TEXT 65535 字节上限，ISSUE-013）。
	MaxCompileLogBytes = 60000

	// DefaultOrganization 题面详情中展示的默认出题组织名称。
	DefaultOrganization = "软件工程课程组"
)

// TruncateUTF8Bytes 按合法 UTF-8 字符边界截断字符串，确保字节数不超过 maxBytes 且不破坏多字节字符（ISSUE-013）。
func TruncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	// 从 maxBytes 回退至合法 UTF-8 rune 起始字节边界
	end := maxBytes
	for end > 0 && (s[end]&0xC0) == 0x80 {
		end--
	}
	return s[:end]
}

// DefaultAllowedLanguagesJSON 将 AllLanguages() 序列化为考试默认的 allowed_languages JSON 字符串。
func DefaultAllowedLanguagesJSON() string {
	b, err := json.Marshal(AllLanguages())
	if err != nil {
		// AllLanguages 为固定字符串切片，Marshal 不会失败；兜底返回最小安全集合。
		return `["CPP17"]`
	}
	return string(b)
}

// ParseAllowedLanguages 解析考试 allowed_languages JSON 数组；为空或解析失败时统一回落至安全默认值 [CPP17]。
func ParseAllowedLanguages(raw string) []Language {
	var langs []Language
	if err := json.Unmarshal([]byte(raw), &langs); err != nil || len(langs) == 0 {
		return []Language{LangCPP17}
	}
	return langs
}

// EffectiveExamState 按数据库 UTC 时间归一化考试有效状态（对应 T01、BR-01）。
func EffectiveExamState(state ExamState, startAt, endAt, dbNow time.Time) ExamState {
	if state == ExamScheduled {
		if !dbNow.Before(endAt) {
			return ExamGrading
		}
		if !dbNow.Before(startAt) {
			return ExamRunning
		}
	}
	if state == ExamRunning && !dbNow.Before(endAt) {
		return ExamGrading
	}
	return state
}

// IsExamSubmissionWindowOpen 统一校验考试是否处于可提交窗口 [start_at, end_at)（对应 T01、BR-01）。
func IsExamSubmissionWindowOpen(state ExamState, startAt, endAt, dbNow time.Time) bool {
	eff := EffectiveExamState(state, startAt, endAt, dbNow)
	return eff == ExamRunning && !dbNow.Before(startAt) && dbNow.Before(endAt)
}
