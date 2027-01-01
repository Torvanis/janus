package httpapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/torvanis/janus/internal/store"
	"github.com/torvanis/janus/internal/subscription"
)

// userPurgeBatch is how many accounts the deleted-content purge lists at a time.
const userPurgeBatch = 200

// PurgeHeldContent is the retention purge's content step (run by the daily
// purge job): deleted accounts whose 30-day hold has ended lose their
// content, and conversations people deleted themselves more than 30 days
// ago are removed for good. Returns the number of accounts plus
// conversations purged.
func (s *Server) PurgeHeldContent(ctx context.Context, now time.Time) int64 {
	n := purgeInBatches(ctx, userPurgeBatch, func() (listed, purged int) {
		ids, err := s.Store.HeldUsersDue(ctx, now, userPurgeBatch)
		if err != nil {
			s.Logger.WarnContext(ctx, "list deleted accounts to purge", "error", err.Error())
			return 0, 0
		}
		for _, id := range ids {
			if err := s.purgeUserContent(ctx, id); err != nil {
				s.Logger.WarnContext(ctx, "purge deleted account content", "error", err.Error(), "user_id", id)
				continue
			}
			purged++
		}
		return len(ids), purged
	})
	return n + s.chatPurgeDeleted(ctx, now)
}

// purgeUserContent removes a deleted person's files from storage, revokes
// their personal subscriptions at the vendor, then deletes the rows.
func (s *Server) purgeUserContent(ctx context.Context, userID string) error {
	u, err := s.Store.UserByID(ctx, userID)
	if err != nil {
		return err
	}
	if u.IsActive {
		return nil
	}
	atts, err := s.Store.ChatAttachmentsForUser(ctx, userID)
	if err != nil {
		return err
	}
	if err := s.chatDeleteAttachments(ctx, atts); err != nil {
		return err
	}
	if conns, err := s.Store.ListUserSubscriptions(ctx, userID); err == nil {
		for _, c := range conns {
			full, err := s.Store.SubscriptionByID(ctx, c.ID)
			if err != nil {
				continue
			}
			s.revokeSubscriptionAtVendor(ctx, full)
		}
	}
	return s.Store.PurgeUserContent(ctx, userID)
}

// revokeSubscriptionAtVendor revokes a connection's refresh token at the
// vendor (best effort, bounded); the caller deletes the row. It does nothing
// while someone else has the same vendor account connected.
func (s *Server) revokeSubscriptionAtVendor(ctx context.Context, conn *store.SubscriptionConnection) {
	provider, ok := subscription.Get(conn.Provider)
	if !ok || s.Cipher == nil || s.subscriptionShared(ctx, conn.Provider, conn.AccountSubject, conn.UserID) {
		return
	}
	refresh, err := s.Cipher.Decrypt(conn.EncryptedRefreshToken())
	if err != nil || refresh == "" {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := provider.Revoke(rctx, s.ownPersonalClient(ctx, provider), refresh); err != nil {
		s.Logger.WarnContext(ctx, "revoke subscription at vendor", "subscription_id", conn.ID, "provider", conn.Provider, "error", err.Error())
	}
}

// subscriptionShared reports whether someone other than userID has this
// vendor account connected. Then nothing may be revoked at the vendor: xAI
// does not document whether revoking one sign-in ends the account's others
// (RFC 7009 leaves it to the server). When unsure, it says yes.
func (s *Server) subscriptionShared(ctx context.Context, provider, subject, userID string) bool {
	shared, err := s.Store.SubscriptionHeldByOthers(ctx, provider, subject, userID)
	if err != nil {
		s.Logger.WarnContext(ctx, "look up shared subscription account", "provider", provider, "error", err.Error())
	}
	return shared || err != nil
}

// chatPurgeDeleted removes conversations their owner deleted more than
// store.ChatDeletePurgeAfter ago (files first, then rows).
func (s *Server) chatPurgeDeleted(ctx context.Context, now time.Time) int64 {
	return purgeInBatches(ctx, chatSweepBatch, func() (listed, purged int) {
		stale, err := s.Store.StaleDeletedChats(ctx, now.Add(-store.ChatDeletePurgeAfter), chatSweepBatch)
		if err != nil {
			s.Logger.WarnContext(ctx, "list deleted chats to purge", "error", err.Error())
			return 0, 0
		}
		for _, c := range stale {
			if err := s.chatPurge(ctx, c); err != nil {
				s.Logger.WarnContext(ctx, "purge deleted chat", "error", err.Error(), "conversation_id", c.ID)
				continue
			}
			purged++
		}
		return len(stale), purged
	})
}

// purgeInBatches repeats batch until one comes back short or removes
// nothing (what is left keeps failing), so one daily run catches up however
// much there is. Returns how many were purged.
func purgeInBatches(ctx context.Context, size int, batch func() (listed, purged int)) (total int64) {
	for ctx.Err() == nil {
		listed, purged := batch()
		total += int64(purged)
		if listed < size || purged == 0 {
			break
		}
	}
	return total
}

// handlePurgeUserContent deletes a deleted person's held content now,
// instead of waiting for the end of the hold.
func (s *Server) handlePurgeUserContent(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	user, err := s.Store.UserByID(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		WriteError(w, r, ErrNotFoundf("That user"))
		return
	}
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if user.IsActive || user.DeletedAt == nil {
		WriteError(w, r, ErrInvalidRequest("Only a deleted person’s content can be deleted. Delete the person first."))
		return
	}
	if err := s.purgeUserContent(r.Context(), id); err != nil {
		WriteError(w, r, err)
		return
	}
	s.audit(r, "user_content_purged", "user", id, map[string]any{"email": user.Email}, nil)
	updated, err := s.Store.UserByID(r.Context(), id)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"user": updated})
}
