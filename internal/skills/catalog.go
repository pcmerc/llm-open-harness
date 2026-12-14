package skills

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/pcmerc/llm-open-harness/internal/store"
)

// PrefsOff is the key in a user's preferences that lists the ids of
// shared skills they turned off for themselves.
const PrefsOff = "skills_off"

// StoreCatalog is the skills one user may use, read from the store: their
// own enabled skills, then enabled shared skills they haven't turned off.
// When names clash, the user's own skill wins, then the oldest shared one.
type StoreCatalog struct {
	Store  *store.Store
	UserID string
}

// ForUser returns the catalog of userID.
func ForUser(st *store.Store, userID string) *StoreCatalog {
	return &StoreCatalog{Store: st, UserID: userID}
}

// Off returns the shared skills the user turned off, from their prefs.
func Off(ctx context.Context, st *store.Store, userID string) (map[string]bool, error) {
	raw, err := st.GetPrefs(ctx, userID)
	if err != nil {
		return nil, err
	}
	var p map[string]json.RawMessage
	_ = json.Unmarshal([]byte(raw), &p)
	var ids []string
	_ = json.Unmarshal(p[PrefsOff], &ids)
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// usable lists the skills in effect, one per name, own first.
func (c *StoreCatalog) usable(ctx context.Context) ([]*store.Skill, error) {
	all, err := c.Store.ListSkills(ctx, c.UserID, store.SkillsOwnAndShared)
	if err != nil {
		return nil, err
	}
	off, err := Off(ctx, c.Store, c.UserID)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []*store.Skill
	for _, own := range []bool{true, false} {
		for _, sk := range all {
			if (sk.UserID == c.UserID) != own || !sk.Enabled || seen[sk.Name] {
				continue
			}
			// ListSkills returns only others' skills shared with everyone
			// or with one of the user's teams; the user may turn those off.
			if !own && off[sk.ID] {
				continue
			}
			seen[sk.Name] = true
			out = append(out, sk)
		}
	}
	return out, nil
}

// List implements Catalog.
func (c *StoreCatalog) List(ctx context.Context) ([]Summary, error) {
	list, err := c.usable(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Summary, 0, len(list))
	for _, sk := range list {
		out = append(out, Summary{ID: sk.ID, Name: sk.Name, Description: sk.Description, Shared: sk.UserID != c.UserID})
	}
	return out, nil
}

// Load implements Catalog.
func (c *StoreCatalog) Load(ctx context.Context, name string) (*Bundle, bool, error) {
	list, err := c.usable(ctx)
	if err != nil {
		return nil, false, err
	}
	for _, sk := range list {
		if sk.Name != name {
			continue
		}
		full, err := c.Store.GetSkill(ctx, sk.ID, true)
		if err != nil {
			return nil, false, err
		}
		b, err := Parse(full.Files, Limits{})
		if err != nil {
			return nil, false, fmt.Errorf("skill %s: %v", name, err)
		}
		return b, true, nil
	}
	return nil, false, nil
}
