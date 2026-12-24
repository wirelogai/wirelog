package backup

import (
	"slices"
	"time"
)

// retentionPlan lists what may be deleted.
type retentionPlan struct {
	// sets are whole weeks. Within one, differentials come before their base,
	// so an interrupted deletion never leaves one without its base.
	sets [][]string
	// unfinished are directories that the owner record does not list.
	unfinished []string
}

// planRetention decides what to delete. Only whole sets go, only when every
// member is older than the limit, and never the newest set or the one that
// holds the newest full backup. If any manifest cannot be read, nothing goes:
// it might need a base that looks unused.
func planRetention(now time.Time, limit, unfinishedAfter time.Duration, view *contents) retentionPlan {
	var plan retentionPlan
	if len(view.unreadable) > 0 || len(view.manifests) == 0 {
		return plan
	}
	made := madeTimes(now, view.manifests)
	sets := make(map[string][]string)
	newestFull := ""
	for _, m := range view.manifests {
		sets[m.setID()] = append(sets[m.setID()], m.ID)
		if m.Kind == Full {
			newestFull = m.ID
		}
	}
	newestSet := view.manifests[len(view.manifests)-1].setID()

	for setID, ids := range sets {
		slices.Sort(ids)
		if setID == newestSet || setID == newestFull || now.Sub(made[ids[len(ids)-1]]) <= limit {
			continue
		}
		slices.Reverse(ids)
		plan.sets = append(plan.sets, ids)
	}
	slices.SortFunc(plan.sets, slices.Compare)

	for _, id := range view.unfinished {
		// One far in the future is no attempt in progress either.
		began, err := idTime(id)
		if err == nil && now.Sub(began).Abs() > unfinishedAfter {
			plan.unfinished = append(plan.unfinished, id)
		}
	}
	return plan
}
