package mihon

import (
	"bytes"
	"fmt"
)

// MaxCategoryResidueBytes bounds the total unknown category fields in a
// decoded backup and in one user's retained categories.
const MaxCategoryResidueBytes = 8 << 20

// MaxHistorySourceResidueBytes bounds the additional history and source
// entries retained from one backup.
const MaxHistorySourceResidueBytes = 8 << 20

// MarshalOrphanHistory stores the unmatched messages carrying unknown fields.
func MarshalOrphanHistory(history []History) []byte {
	var data encoder
	for _, h := range history {
		data.bytes(1, h.marshal())
	}
	return data
}

func UnmarshalOrphanHistory(data []byte) ([]History, error) {
	if len(data) > MaxHistorySourceResidueBytes {
		return nil, ErrTooLarge
	}
	var history []History
	d := &decoder{memoryBudget: memoryBudget{left: 4 * MaxHistorySourceResidueBytes}}
	err := forEachField(data, func(f field) error {
		if f.num != 1 {
			return fmt.Errorf("unexpected orphan history field %d", f.num)
		}
		return message(d, f, &history, d.history)
	})
	return history, err
}

// MergeCategoryResidue keeps the stored wire fields in order and appends
// incoming occurrences that have no byte-identical counterpart. A field's
// multiplicity is the larger of the stored and incoming counts. maxGrowth
// is the user's remaining byte allowance.
func MergeCategoryResidue(existing, incoming []byte, maxGrowth int) ([]byte, error) {
	return mergeResidue(existing, incoming, maxGrowth, "category")
}

// MergeHistoryResidue joins unknown fields when previously unmatched history
// now refers to a listed chapter. An already imported occurrence stays single.
func MergeHistoryResidue(existing, incoming []byte) ([]byte, error) {
	return mergeResidue(existing, incoming, MaxHistorySourceResidueBytes, "history")
}

func mergeResidue(existing, incoming []byte, maxGrowth int, kind string) ([]byte, error) {
	if bytes.Equal(existing, incoming) {
		return existing, nil
	}

	if len(existing) == 0 {
		if len(incoming) > maxGrowth {
			return nil, fmt.Errorf("%s residue exceeds merge limit: %w", kind, ErrTooLarge)
		}
		return incoming, nil
	}
	// Index the smaller blob to limit scratch space when one side is large.
	indexed, other := incoming, existing
	indexedOrigin, otherOrigin := "incoming", "stored"
	if len(existing) < len(incoming) {
		indexed, other = existing, incoming
		indexedOrigin, otherOrigin = "stored", "incoming"
	}
	type occurrences struct{ remaining, matched int }
	counts := map[string]*occurrences{}
	// Charge each distinct field for its copied bytes, counters and map
	// slots, including space for map growth.
	const entryCost = 128
	scratch := memoryBudget{left: 32 << 20}
	if err := forEachField(indexed, func(f field) error {
		count := counts[string(f.raw)]
		if count == nil {
			if err := scratch.charge(entryCost + len(f.raw)); err != nil {
				return fmt.Errorf("%s residue merge exceeds scratch budget: %w", kind, err)
			}
			count = &occurrences{}
			counts[string(f.raw)] = count
		}
		count.remaining++
		return nil
	}); err != nil {
		return nil, fmt.Errorf("%s %s residue: %w", indexedOrigin, kind, err)
	}

	missing := len(incoming)
	if err := forEachField(other, func(f field) error {
		if count := counts[string(f.raw)]; count != nil && count.remaining > 0 {
			count.remaining--
			count.matched++
			missing -= len(f.raw)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("%s %s residue: %w", otherOrigin, kind, err)
	}
	if missing == 0 {
		return existing, nil
	}

	if missing > maxGrowth {
		return nil, fmt.Errorf("%s residue exceeds merge limit: %w", kind, ErrTooLarge)
	}
	merged := append(make([]byte, 0, len(existing)+missing), existing...)
	err := forEachField(incoming, func(f field) error {
		if count := counts[string(f.raw)]; count != nil && count.matched > 0 {
			count.matched--
		} else {
			merged = append(merged, f.raw...)
		}
		return nil
	})
	return merged, err
}
