package graphstore

import (
	"context"
	"errors"
)

var (
	// ErrGenerationServiceSealed means verification froze this Service family.
	ErrGenerationServiceSealed = errors.New("graphstore: staged Service family is sealed")
	// ErrGenerationServiceUnverified means a frozen Service family was not certified.
	ErrGenerationServiceUnverified = errors.New("graphstore: sealed Service family is not verified")
)

type serviceFamilySet [4]uint64

func (s *serviceFamilySet) add(family byte) {
	s[family/64] |= uint64(1) << (family % 64)
}

func (s *serviceFamilySet) include(other serviceFamilySet) {
	for i := range s {
		s[i] |= other[i]
	}
}

func (s serviceFamilySet) overlaps(other serviceFamilySet) bool {
	for i := range s {
		if s[i]&other[i] != 0 {
			return true
		}
	}
	return false
}

// GenerationServiceSeal identifies certified immutable Service families
// within a single hidden generation.
type GenerationServiceSeal struct {
	owner    *Generation
	families serviceFamilySet
}

// Matches binds this certification to the exact selector target and families.
func (s GenerationServiceSeal) Matches(target *Generation, staged uint64, families ...byte) bool {
	if target == nil || s.owner != target || target.id != staged {
		return false
	}
	var expected serviceFamilySet
	for _, family := range families {
		expected.add(family)
	}
	return s.families == expected
}

// SealServiceRows freezes and verifies the named Service families on this
// generation's reserved cut. Unrelated families and Graph rows remain
// writable. The caller aborts the generation if verification fails.
func (g *Generation) SealServiceRows(
	ctx context.Context, verify func(*ReadView, GenerationRows) error, families ...byte,
) (GenerationServiceSeal, error) {
	var familySet serviceFamilySet
	for _, family := range families {
		familySet.add(family)
	}
	if verify == nil || familySet == (serviceFamilySet{}) {
		return GenerationServiceSeal{}, ErrGenerationServiceUnverified
	}
	db := g.db
	if err := g.freezeServiceRows(ctx, familySet); err != nil {
		return GenerationServiceSeal{}, err
	}
	if err := g.InspectBase(ctx, verify); err != nil {
		return GenerationServiceSeal{}, err
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return GenerationServiceSeal{}, err
	}
	if err := db.available(); err != nil {
		return GenerationServiceSeal{}, err
	}
	if err := g.checkBaseLocked(); err != nil {
		return GenerationServiceSeal{}, err
	}
	g.verifiedService.include(familySet)
	return GenerationServiceSeal{owner: g, families: familySet}, nil
}

func (g *Generation) freezeServiceRows(ctx context.Context, families serviceFamilySet) error {
	g.db.mu.Lock()
	defer g.db.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := g.db.available(); err != nil {
		return err
	}
	if err := g.checkBaseLocked(); err != nil {
		return err
	}
	if g.frozenService.overlaps(families) {
		return ErrGenerationServiceSealed
	}
	g.frozenService.include(families)
	return nil
}
