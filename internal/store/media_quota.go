package store

import (
	"context"
	"fmt"
	"sort"
	"time"
)

// Media quotas: limits on the pictures, videos and sound people make.
//
// Token, request and spend quotas cannot limit media on their own: a
// self-hosted image or video model is often priced at $0, so a spend quota
// never fills, and one request can make ten pictures or a minute of video.
// Each media kind therefore has its own measures:
//
//   - count: images, videos or sound clips made;
//   - time: minutes of video, sound or transcribed audio (stored in seconds,
//     the way spend is stored in nano-USD);
//   - spend: what that kind of media cost, from the billed cost (a $0 model
//     simply never fills it; count and time cover that case).
//
// What a request made is recorded on its usage event (media_kind,
// media_count, media_seconds), so these quotas are summed from the event log
// like rolling and team quotas: no ledger to drift. A media request reserves
// what it plans to make (quota_hold) before the upstream is called, inside a
// transaction that locks the quota rows, so two requests cannot both take
// the last image. The hold is released once the request's usage event is
// written (the actual amount then counts) or when it made nothing.

// Media kinds recorded on usage events (usage_event.media_kind). Image and
// video share their names with the kept-file kinds.
const (
	MediaKindSound         = "sound"
	MediaKindTranscription = "transcription"
)

// Media quota metrics.
const (
	MetricImageCount           = "image_count"
	MetricImageCostUSD         = "image_cost_usd"
	MetricVideoCount           = "video_count"
	MetricVideoMinutes         = "video_minutes"
	MetricVideoCostUSD         = "video_cost_usd"
	MetricSoundCount           = "sound_count"
	MetricSoundMinutes         = "sound_minutes"
	MetricSoundCostUSD         = "sound_cost_usd"
	MetricTranscriptionMinutes = "transcription_minutes"
	MetricTranscriptionCostUSD = "transcription_cost_usd"
)

// Media measures.
const (
	MediaMeasureCount = "count"
	MediaMeasureTime  = "time"
	MediaMeasureCost  = "cost"
)

type mediaMetricDef struct{ kind, measure string }

var mediaMetrics = map[string]mediaMetricDef{
	MetricImageCount:           {MediaKindImage, MediaMeasureCount},
	MetricImageCostUSD:         {MediaKindImage, MediaMeasureCost},
	MetricVideoCount:           {MediaKindVideo, MediaMeasureCount},
	MetricVideoMinutes:         {MediaKindVideo, MediaMeasureTime},
	MetricVideoCostUSD:         {MediaKindVideo, MediaMeasureCost},
	MetricSoundCount:           {MediaKindSound, MediaMeasureCount},
	MetricSoundMinutes:         {MediaKindSound, MediaMeasureTime},
	MetricSoundCostUSD:         {MediaKindSound, MediaMeasureCost},
	MetricTranscriptionMinutes: {MediaKindTranscription, MediaMeasureTime},
	MetricTranscriptionCostUSD: {MediaKindTranscription, MediaMeasureCost},
}

// MediaMetrics lists the media quota metrics in display order.
var MediaMetrics = []string{
	MetricImageCount, MetricImageCostUSD,
	MetricVideoCount, MetricVideoMinutes, MetricVideoCostUSD,
	MetricSoundCount, MetricSoundMinutes, MetricSoundCostUSD,
	MetricTranscriptionMinutes, MetricTranscriptionCostUSD,
}

// MediaMetric reports the media kind and measure of a media quota metric;
// ok is false for the token, spend and request metrics.
func MediaMetric(metric string) (kind, measure string, ok bool) {
	d, ok := mediaMetrics[metric]
	return d.kind, d.measure, ok
}

// IsMediaMetric reports a media quota metric.
func IsMediaMetric(metric string) bool { _, ok := mediaMetrics[metric]; return ok }

// IsCostMetric reports a metric counted in nano-USD (total spend or a media
// kind's spend).
func IsCostMetric(metric string) bool {
	if metric == MetricCostUSD {
		return true
	}
	_, measure, ok := MediaMetric(metric)
	return ok && measure == MediaMeasureCost
}

// IsTimeMetric reports a metric counted in seconds and shown in minutes.
func IsTimeMetric(metric string) bool {
	_, measure, ok := MediaMetric(metric)
	return ok && measure == MediaMeasureTime
}

// quotaMetricSQL is the aggregate a quota metric sums over usage events and
// the media kind the events must have ("" for every event).
func quotaMetricSQL(metric string) (expr, mediaKind string, ok bool) {
	switch metric {
	case MetricTokensIn:
		return "COALESCE(SUM(CASE WHEN " + runSQL("client_app") + " THEN 0 ELSE tokens_in END),0)", "", true
	case MetricTokensOut:
		return "COALESCE(SUM(CASE WHEN " + runSQL("client_app") + " THEN 0 ELSE tokens_out END),0)", "", true
	case MetricCostUSD:
		return "COALESCE(SUM(cost_nanousd),0)", "", true
	case MetricRequests:
		return requestCountExpr, "", true
	}
	kind, measure, ok := MediaMetric(metric)
	if !ok {
		return "", "", false
	}
	switch measure {
	case MediaMeasureCount:
		return "COALESCE(SUM(media_count),0)", kind, true
	case MediaMeasureTime:
		return "CAST(ROUND(COALESCE(SUM(media_seconds),0)) AS BIGINT)", kind, true
	default:
		return "COALESCE(SUM(cost_nanousd),0)", kind, true
	}
}

var mediaQuotaMigration = migration{name: "0094_media_quotas", stmt: []string{
	`ALTER TABLE usage_event ADD COLUMN media_kind TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE usage_event ADD COLUMN media_count BIGINT NOT NULL DEFAULT 0`,
	`ALTER TABLE usage_event ADD COLUMN media_seconds DOUBLE PRECISION NOT NULL DEFAULT 0`,
	`CREATE INDEX IF NOT EXISTS idx_usage_media_user ON usage_event(user_id, media_kind, created_at) WHERE media_kind <> ''`,
	`CREATE TABLE IF NOT EXISTS quota_hold (
		id TEXT PRIMARY KEY,
		quota_id TEXT NOT NULL,
		ref TEXT NOT NULL,
		amount BIGINT NOT NULL,
		expires_at TEXT NOT NULL,
		created_at TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_quota_hold_quota ON quota_hold(quota_id, expires_at)`,
	`CREATE INDEX IF NOT EXISTS idx_quota_hold_ref ON quota_hold(ref)`,
}, down: []string{
	`DROP INDEX IF EXISTS idx_quota_hold_ref`,
	`DROP INDEX IF EXISTS idx_quota_hold_quota`,
	`DROP TABLE IF EXISTS quota_hold`,
	`DROP INDEX IF EXISTS idx_usage_media_user`,
	`ALTER TABLE usage_event DROP COLUMN media_seconds`,
	`ALTER TABLE usage_event DROP COLUMN media_count`,
	`ALTER TABLE usage_event DROP COLUMN media_kind`,
}}

// QuotaHoldItem is one quota a media request must fit, and how much of it
// the request plans to use.
type QuotaHoldItem struct {
	Quota       *Quota
	Amount      int64
	WindowStart time.Time
}

// QuotaHoldBreach is the quota a request did not fit: Used is what was
// already recorded plus what other requests hold, Amount what this one asked.
type QuotaHoldBreach struct {
	Quota  *Quota
	Used   int64
	Amount int64
}

// ReserveQuotaHolds checks every item and, when all fit, holds each item's
// amount under ref until expires. It is all or nothing. The quota rows are
// locked first (in id order) so concurrent reservations on the same quota
// run one after another and cannot both take the last unit. recorded reads
// a quota's recorded usage through the transaction's store.
//
// An item fits when recorded + held + amount <= limit; an item with no
// amount (a spend the request cannot price up front) fits while the quota
// is not used up.
func (s *Store) ReserveQuotaHolds(ctx context.Context, ref string, expires time.Time, items []QuotaHoldItem,
	recorded func(tx *Store, it QuotaHoldItem) (int64, error)) (*QuotaHoldBreach, error) {
	if len(items) == 0 {
		return nil, nil
	}
	sorted := append([]QuotaHoldItem(nil), items...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Quota.ID < sorted[j].Quota.ID })
	var breach *QuotaHoldBreach
	err := s.writeTx(ctx, func(tx *Store) error {
		now := FormatTime(nowUTC())
		for _, it := range sorted {
			// Row lock (PostgreSQL) / write lock (SQLite): the portable
			// lock the rest of the store uses.
			if err := tx.exec(ctx, `UPDATE quota SET id = id WHERE id = ?`, it.Quota.ID); err != nil {
				return err
			}
		}
		for _, it := range sorted {
			used, err := recorded(tx, it)
			if err != nil {
				return err
			}
			var held int64
			if err := tx.queryRow(ctx, `SELECT COALESCE(SUM(amount),0) FROM quota_hold WHERE quota_id = ? AND expires_at > ?`,
				it.Quota.ID, now).Scan(&held); err != nil {
				return fmt.Errorf("read quota holds: %w", err)
			}
			used += held
			if used+it.Amount > it.Quota.Limit || (it.Amount <= 0 && used >= it.Quota.Limit) {
				breach = &QuotaHoldBreach{Quota: it.Quota, Used: used, Amount: it.Amount}
				return nil
			}
		}
		for _, it := range sorted {
			if it.Amount <= 0 {
				continue
			}
			if err := tx.exec(ctx, `INSERT INTO quota_hold (id, quota_id, ref, amount, expires_at, created_at) VALUES (?,?,?,?,?,?)`,
				NewID(), it.Quota.ID, ref, it.Amount, FormatTime(expires), now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return breach, nil
}

// HeldQuota is what live holds take from a quota right now.
func (s *Store) HeldQuota(ctx context.Context, quotaID string) (int64, error) {
	var held int64
	err := s.queryRow(ctx, `SELECT COALESCE(SUM(amount),0) FROM quota_hold WHERE quota_id = ? AND expires_at > ?`,
		quotaID, FormatTime(nowUTC())).Scan(&held)
	return held, err
}

// ReleaseQuotaHolds drops every hold made under ref.
func (s *Store) ReleaseQuotaHolds(ctx context.Context, ref string) error {
	if ref == "" {
		return nil
	}
	return s.exec(ctx, `DELETE FROM quota_hold WHERE ref = ?`, ref)
}

// MoveQuotaHolds hands the holds made under from to to (a video request's
// holds pass to the job it started) with a new expiry.
func (s *Store) MoveQuotaHolds(ctx context.Context, from, to string, expires time.Time) error {
	if from == "" || to == "" {
		return nil
	}
	return s.exec(ctx, `UPDATE quota_hold SET ref = ?, expires_at = ? WHERE ref = ?`, to, FormatTime(expires), from)
}

// PurgeExpiredQuotaHolds deletes holds past their expiry (a replica that
// stopped before releasing them). Expired holds already count for nothing.
func (s *Store) PurgeExpiredQuotaHolds(ctx context.Context) (int64, error) {
	n, err := s.execCount(ctx, `DELETE FROM quota_hold WHERE expires_at <= ?`, FormatTime(nowUTC()))
	if err != nil {
		return 0, fmt.Errorf("purge quota holds: %w", err)
	}
	return n, nil
}
