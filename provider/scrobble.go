package provider

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"slices"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// applyScrobble preserves live progress while letting only the host decide
// completion. Terminal events pause Trakt; completed plays use the same
// convergent history path as MARK_WATCHED, never Trakt's percentage threshold.
func (s *Server) applyScrobble(ctx context.Context, client *apiClient, stopAt time.Time, operation pluginv1.WatchSyncOperation, group eventGroup) *pluginv1.WatchSyncFault {
	index := group.pending[0]
	event := group.events[index]
	if kind := mediaKind(event.GetMedia()); kind != kindMovie && kind != kindEpisode {
		group.reject(index, "Trakt scrobbles movies and episodes only")
		return nil
	}
	if math.IsNaN(event.GetPositionSeconds()) || math.IsInf(event.GetPositionSeconds(), 0) || math.IsNaN(event.GetDurationSeconds()) || math.IsInf(event.GetDurationSeconds(), 0) {
		group.reject(index, "Scrobble position and duration must be finite")
		return nil
	}
	completed := operation == pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP && event.GetCompleted()
	if completed {
		if _, problem := localPlayFrom(event, true); problem != "" {
			group.reject(index, problem)
			return nil
		}
	}
	path := "/scrobble/start"
	switch operation {
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_PAUSE:
		path = "/scrobble/pause"
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP:
		path = "/scrobble/pause"
	}
	status, _, fault := client.do(ctx, http.MethodPost, path, nil, scrobblePayload(event, s.clock()), nil)
	if fault != nil && operation == pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP &&
		(status == http.StatusNotFound || status == http.StatusConflict || status == http.StatusUnprocessableEntity) {
		// A replay may find no active scrobble. A refusal alone proves nothing;
		// only Trakt's explicit no-watching response satisfies this step.
		watchingStatus, _, watchingFault := client.do(ctx, http.MethodGet, "/users/me/watching", nil, nil, nil)
		switch {
		case watchingFault != nil:
			fault = watchingFault
		case watchingStatus == http.StatusNoContent:
			fault = nil
		default:
			fault = temporaryFault("Trakt still reports active playback; the terminal event will be retried")
		}
	}
	if fault != nil {
		return group.fail([]int{index}, fault)
	}
	if completed {
		if fault := s.applyWatched(ctx, client, stopAt, group); fault != nil {
			return fault
		}
		result := group.out[index]
		if result.GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED && result.GetStatus() != pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE {
			return nil
		}
		if fault := clearCompletedPlayback(ctx, client, event, s.clock()); fault != nil {
			return group.fail([]int{index}, fault)
		}
		return nil
	}
	group.set(index, pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED)
	return nil
}

// scrobblePayload names an episode by its own ids, or by its show's ids and
// its season and episode numbers when it has none.
func scrobblePayload(event *pluginv1.WatchSyncEvent, now time.Time) map[string]any {
	progress := 0.0
	if event.GetDurationSeconds() > 0 {
		progress = min(100, max(0, event.GetPositionSeconds()/event.GetDurationSeconds()*100))
	}
	payload := map[string]any{
		"progress":    progress,
		"app_version": "Silo",
		"app_date":    now.UTC().Format("2006-01-02"),
	}
	media := event.GetMedia()
	ids := traktIDsFrom(media.GetExternalIds())
	switch {
	case mediaKind(media) != kindEpisode:
		payload["movie"] = map[string]any{"ids": ids}
	case hasAnyID(ids):
		payload["episode"] = map[string]any{"ids": ids}
	default:
		payload["show"] = map[string]any{"ids": traktIDsFrom(media.GetSeriesExternalIds())}
		payload["episode"] = map[string]any{"season": media.GetSeasonNumber(), "number": media.GetEpisodeNumber()}
	}
	return payload
}

// Delete only this title's matching resume record. A failed cleanup is retried
// through history reconciliation, so it cannot increment an already saved play.
func clearCompletedPlayback(ctx context.Context, client *apiClient, event *pluginv1.WatchSyncEvent, now time.Time) *pluginv1.WatchSyncFault {
	var playback []traktPlayback
	if _, _, fault := client.do(ctx, http.MethodGet, "/sync/playback", nil, nil, &playback); fault != nil {
		return fault
	}
	media := event.GetMedia()
	key := event.GetProviderItemKey()
	if key == "" {
		key = localPlayKey(mediaKind(media), media.GetExternalIds(), media.GetSeriesExternalIds(), media.GetSeasonNumber(), media.GetEpisodeNumber())
	}
	progress := scrobblePayload(event, now)["progress"].(float64)
	for _, item := range playback {
		if item.ID <= 0 || item.Type != mediaKind(media) || math.Abs(item.Progress-progress) > 0.1 {
			continue
		}
		keys := remoteItemKeys(traktHistoryItem{Type: item.Type, Movie: item.Movie, Show: item.Show, Episode: item.Episode})
		if !slices.Contains(keys, key) {
			continue
		}
		status, _, fault := client.do(ctx, http.MethodDelete, fmt.Sprintf("/sync/playback/%d", item.ID), nil, nil, nil)
		if fault != nil && status != http.StatusNotFound {
			return fault
		}
	}
	return nil
}
