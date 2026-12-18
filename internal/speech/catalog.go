package speech

// Style describes a whitelisted VOICEVOX speaker style loaded from 0.vvm.
type Style struct {
	ID   int
	Name string
	VVM  string
}

// DefaultStyleID is Zundamon Normal (0.vvm).
const DefaultStyleID = 3

// Whitelisted 0.vvm Zundamon basic 4 styles ONLY (IDs: 3, 1, 7, 5).
// Whisper (22), Herohero (75), etc. require separate VVM models and are intentionally excluded
// to prevent permanent ONNX Runtime memory bloat.
var allowedStyles = map[int]Style{
	3: {ID: 3, Name: "ずんだもん（ノーマル）", VVM: "0.vvm"},
	1: {ID: 1, Name: "ずんだもん（あまあま）", VVM: "0.vvm"},
	7: {ID: 7, Name: "ずんだもん（ツンツン）", VVM: "0.vvm"},
	5: {ID: 5, Name: "ずんだもん（セクシー）", VVM: "0.vvm"},
}

var orderedStyleIDs = []int{3, 1, 7, 5}

// ValidateStyleID returns the Style if id is in the 0.vvm whitelist.
func ValidateStyleID(id int) (Style, bool) {
	st, ok := allowedStyles[id]
	return st, ok
}

// AllowedStyles returns the whitelisted 0.vvm styles in canonical display order.
func AllowedStyles() []Style {
	out := make([]Style, 0, len(orderedStyleIDs))
	for _, id := range orderedStyleIDs {
		out = append(out, allowedStyles[id])
	}
	return out
}
