package instance

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

const (
	b1 = "20260101T000000Z"
	b2 = "20260102T000000Z"
	b3 = "20260103T000000Z"
)

func TestDecideCoversTheStartUpTable(t *testing.T) {
	mine := func(known ...string) *DiskView {
		return &DiskView{Kind: DiskInstance, InstanceID: "I", DiskID: "D", Known: known}
	}
	disk := func(kind DiskKind) *DiskView { return &DiskView{Kind: kind, DiskID: "D", Problem: "why"} }
	none := &BucketView{Kind: BucketNotConfigured}
	unusable := &BucketView{Kind: BucketUnusable, Problem: "no route"}
	bucket := func(instanceID, active string, backups ...string) *BucketView {
		return &BucketView{Kind: BucketReached, InstanceID: instanceID, ActiveDisk: active, Backups: backups}
	}

	tests := []struct {
		name   string
		disk   *DiskView
		bucket *BucketView
		reason string
		want   Action
	}{
		{"instance, no bucket", mine(), none, "no backup bucket", StartUnprotected},
		{"instance, unreachable", mine(b1), unusable, "no route", StartUnprotected},
		{"instance, empty bucket", mine(), bucket("", ""), "claiming", Claim},
		{"instance that knew backups, emptied bucket", mine(b1), bucket("", ""), "claiming", Claim},
		{"instance, same, no backups yet", mine(), bucket("I", "D"), "agree", Start},
		{"instance, same, all known", mine(b1, b2), bucket("I", "D", b1, b2), "agree", Start},
		{"instance, same, began one it never finished", mine(b1, b2), bucket("I", "D", b1), "agree", Start},
		{"instance, same, manifest written but not recorded", mine(b1, b2), bucket("I", "D", b1, b2), "agree", Start},
		{"restored disk ignores older backups", mine(b2), bucket("I", "D", b1, b2), "agree", Start},
		{"instance, same, newer backup", mine(b1), bucket("I", "D", b1, b2), "stale", Refuse},
		{"instance, same, unknown between known ones", mine(b1, b3), bucket("I", "D", b1, b2, b3), b2, Refuse},
		{"instance, same, knows nothing", mine(), bucket("I", "D", b1), "stale", Refuse},
		{"instance, another disk took over before its first backup", mine(b1), bucket("I", "E", b1), "took over", Refuse},
		{"instance, owner record deleted", mine(b1), bucket("I", "", b1), "claiming", Claim},
		{"instance, owner record deleted, newer backup", mine(b1), bucket("I", "", b1, b2), "stale", Refuse},
		{"instance, another instance", mine(b1), bucket("J", "D"), "another WireLog instance", Refuse},
		{"instance, another instance with backups", mine(b1), bucket("J", "E", b1), "another WireLog instance", Refuse},

		{"empty, no bucket", disk(DiskEmpty), none, "without backups", Fresh},
		{"empty, unreachable", disk(DiskEmpty), unusable, "no route", Refuse},
		{"empty, no backups", disk(DiskEmpty), bucket("", ""), "new instance", Fresh},
		{"empty, claimed but no backups", disk(DiskEmpty), bucket("I", "E"), "new instance", Fresh},
		{"empty, has backups", disk(DiskEmpty), bucket("I", "E", b1, b2), b2, Restore},

		{"restoring, has backups", disk(DiskRestoring), bucket("I", "E", b1, b2), b2, Restore},
		{"restoring, no bucket", disk(DiskRestoring), none, "did not finish", Refuse},
		{"restoring, unreachable", disk(DiskRestoring), unusable, "no route", Refuse},
		{"restoring, backups gone", disk(DiskRestoring), bucket("I", "E"), "no longer has any", Refuse},

		{"foreign files, no bucket", disk(DiskForeign), none, "not a WireLog instance", Refuse},
		{"foreign files, unreachable", disk(DiskForeign), unusable, "not a WireLog instance", Refuse},
		{"foreign files, backups", disk(DiskForeign), bucket("I", "D", b1), "not a WireLog instance", Refuse},
		{"damaged, no bucket", disk(DiskDamaged), none, "damaged", Refuse},
		{"damaged, backups", disk(DiskDamaged), bucket("I", "D", b1), "damaged", Refuse},
		{"unknown state", disk(DiskKind(99)), none, "unknown", Refuse},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Decide(tt.disk, tt.bucket)
			assert.Equal(t, tt.want, got.Action, got.Reason)
			assert.Contains(t, got.Reason, tt.reason)
		})
	}
}
