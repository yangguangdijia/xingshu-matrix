package investigationadvice

import (
	"slices"
	"strconv"
	"time"

	iv "github.com/yangguangdijia/xingshu-matrix/server/internal/investigation"
)

// Aliases are assigned only after authorization and projection. They are
// meaningful only in their own sealed result, never as cross-snapshot IDs.
func minimize(page iv.Page) (Input, bool) {
	var input Input
	for _, group := range page.Incidents {
		if len(group.Timeline) > maxEvidence-len(input.Evidence) || len(group.Relations) > maxRelations-len(input.Relations) {
			return Input{}, false
		}
		offset := len(input.Evidence)
		for _, row := range group.Timeline {
			if row.Signal != iv.SignalObserved && row.Signal != iv.SignalNeedsReview {
				return Input{}, false
			}
			input.Evidence = append(input.Evidence, Evidence{
				Ref: Ref("e" + strconv.Itoa(len(input.Evidence)+1)), Minute: row.ObservedAt.UTC().Truncate(time.Minute), Signal: row.Signal,
			})
		}
		lookup := func(pos int) (Ref, bool) {
			if pos < 1 || pos > len(group.Timeline) {
				return "", false
			}
			return input.Evidence[offset+pos-1].Ref, true
		}
		for _, edge := range group.Relations {
			left, leftOK := lookup(edge.Left)
			right, rightOK := lookup(edge.Right)
			if !leftOK || !rightOK || left == right || edge.Reason != iv.ReasonSharedObservation || len(edge.Basis) == 0 || len(edge.Basis) > maxReferences {
				return Input{}, false
			}
			link := Relation{Ref: Ref("r" + strconv.Itoa(len(input.Relations)+1)), Left: left, Right: right}
			for _, pos := range edge.Basis {
				ref, ok := lookup(pos)
				if !ok {
					return Input{}, false
				}
				link.Basis = append(link.Basis, ref)
			}
			input.Relations = append(input.Relations, link)
		}
	}
	return input, len(input.Evidence) != 0
}

func validItems(input Input, items []Item) bool {
	if len(items) == 0 || len(items) > maxItems {
		return false
	}
	evidence := make(map[Ref]iv.Signal, len(input.Evidence))
	for _, item := range input.Evidence {
		evidence[item.Ref] = item.Signal
	}
	for _, item := range items {
		if len(item.References) == 0 || len(item.References) > maxReferences {
			return false
		}
		for i, ref := range item.References {
			if len(ref) == 0 || len(ref) > 6 || slices.Contains(item.References[:i], ref) || !validReference(input, evidence, item, ref) {
				return false
			}
		}
	}
	return true
}

func validReference(input Input, evidence map[Ref]iv.Signal, item Item, ref Ref) bool {
	signal, observed := evidence[ref]
	switch {
	case item.Kind == Fact && item.Code == Recorded:
		return observed
	case item.Kind == Fact && item.Code == ReviewSignal,
		item.Kind == Inference && item.Code == PossibleFollowUp:
		return observed && signal == iv.SignalNeedsReview
	case item.Kind == Fact && item.Code == SupportedRelation:
		return slices.ContainsFunc(input.Relations, func(link Relation) bool { return link.Ref == ref })
	case item.Kind == Suggestion && item.Code == ManualReview,
		item.Kind == Unknown && item.Code == CauseUnconfirmed:
		return observed
	default:
		return false
	}
}
