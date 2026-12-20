package followup

import "regexp"

// 随访意图枚举（与 recording 侧字典一致）：生成器优先采用模型给出的 intent_code，
// 否则按标题/目的关键词兜底；意图最终以《随访意图与结果枚举字典》为准。
var knownGeneratedIntents = map[string]bool{
	"revisit": true, "exam": true, "result": true, "medication": true, "observation": true,
	"preop": true, "question": true, "education": true, "care": true, "other": true,
}

func isKnownGeneratedIntent(code string) bool { return knownGeneratedIntents[code] }

var generatedIntentPatterns = []struct {
	intent string
	regex  *regexp.Regexp
}{
	{"preop", regexp.MustCompile(`(术前|手术)`)},
	{"revisit", regexp.MustCompile(`(复查|复诊)`)},
	{"observation", regexp.MustCompile(`(观察|恢复事项)`)},
	{"medication", regexp.MustCompile(`(用药|服药|降压药|吃药)`)},
	{"exam", regexp.MustCompile(`(检查|检验|抽血|胃镜)`)},
	{"result", regexp.MustCompile(`(结果|告知)`)},
	{"education", regexp.MustCompile(`(宣教|饮食|康复|注意事项)`)},
	{"care", regexp.MustCompile(`(安慰|情绪|紧张|焦虑|关怀|安抚)`)},
}

func inferGeneratedIntent(title, purpose string) string {
	text := title + " " + purpose
	for _, item := range generatedIntentPatterns {
		if item.regex.MatchString(text) {
			return item.intent
		}
	}
	return "other"
}
