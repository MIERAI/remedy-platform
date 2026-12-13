package decide

import "fmt"

// Vocab: the version of the where vocabulary (remedy.yaml vocab). The zero value is the vocabulary as it has been
// (Wheres, 17 places): the prompt, the valid values, the drift table and every decision byte for byte as before.
// VocabV02 (the taxonomy contract v0.2) adds the place admission, the conclusion field culprit_object, the rule that a
// constraint object (network policy, quota, limit range, admission policy) is never a stray_object, and the one drift
// table (WhereOfDriftIn) the platform and the scorer share.
type Vocab string

// Vocabularies.
const (
	VocabV1  Vocab = ""
	VocabV02 Vocab = "v0.2"
)

// ParseVocab: "" or v1 (the vocabulary as it has been) or v0.2.
func ParseVocab(s string) (Vocab, error) {
	switch s {
	case "", "v1":
		return VocabV1, nil
	case string(VocabV02):
		return VocabV02, nil
	}
	return "", fmt.Errorf("vocab %q (v1 | v0.2)", s)
}

// On: the vocabulary v0.2 (or later) is in use.
func (v Vocab) On() bool { return v == VocabV02 }

// Wheres: the places of the vocabulary, in prompt order (v0.2 appends admission at the end: the other places keep
// their order).
func (v Vocab) Wheres() []Where {
	if !v.On() {
		return Wheres
	}
	return append(append([]Where(nil), Wheres...), Admission)
}

// ValidWhere: w is a place of the vocabulary.
func (v Vocab) ValidWhere(w string) bool {
	if v.On() && Where(w) == Admission {
		return true
	}
	return ValidWhere(w)
}

// whereDescV02: the lines v0.2 words differently (the taxonomy contract §2.1 / §3.8: a stray object is a thing that
// runs or is selected; a hand-made constraint object takes the place it constrains).
var whereDescV02 = map[Where]string{
	StrayObject: "an object the repository does not declare that runs or is selected (hand-made copy, leftover workload / job / schedule) causes it; deleting it cures it. " +
		"Never a constraint object (network policy, resource quota, limit range, admission policy / webhook): give the place it constrains",
}

// Desc: the line of w shown to the model.
func (v Vocab) Desc(w Where) string {
	if v.On() {
		if d, ok := whereDescV02[w]; ok {
			return d
		}
	}
	return WhereDesc[w]
}
