package i18n

// Key is a stable semantic identifier, not a message, HTTP status, or business
// error code. Callers opt in by choosing a key instead of translating raw text.
type Key string

const (
	StateUnknown     Key = "state.unknown"
	StateUnavailable Key = "state.unavailable"
	StatePending     Key = "state.pending"
	StateCompleted   Key = "state.completed"
	StateFailed      Key = "state.failed"
)

// MissingKey is the fixed catalog sentinel for an unknown key. It does not echo
// untrusted text. Consumers needing custom copy should handle Found explicitly.
const MissingKey = "[missing translation]"

type Translation struct {
	Text   string
	Locale Locale // language actually used; empty when Found is false
	Found  bool
}

type message struct{ chinese, english string }

func entry(key Key) (message, bool) {
	switch key {
	case StateUnknown:
		return message{"未知", "Unknown"}, true
	case StateUnavailable:
		return message{"不可用", "Unavailable"}, true
	case StatePending:
		return message{"待处理", "Pending"}, true
	case StateCompleted:
		return message{"已完成", "Completed"}, true
	case StateFailed:
		return message{"失败", "Failed"}, true
	default:
		return message{}, false
	}
}

// Lookup falls back to the Chinese message when the locale is unsupported or
// the selected translation is empty. Missing keys return a fixed sentinel.
func Lookup(locale Locale, key Key) Translation {
	m, found := entry(key)
	if !found {
		return Translation{Text: MissingKey}
	}
	if locale == English && m.english != "" {
		return Translation{Text: m.english, Locale: English, Found: true}
	}
	if m.chinese != "" {
		return Translation{Text: m.chinese, Locale: Default, Found: true}
	}
	return Translation{Text: MissingKey}
}
