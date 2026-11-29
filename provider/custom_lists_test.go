package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/proto"
)

func TestCustomListsDiscoverPrivateOwnedAndLikedAndPageMembers(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+testAccessToken {
			t.Error("custom list read lost its connection credentials")
		}
		page := r.URL.Query().Get("page")
		w.Header().Set("X-Pagination-Page-Count", "1")
		switch r.URL.Path {
		case "/users/me/lists":
			w.Header().Set("X-Pagination-Page-Count", "2")
			if page == "1" {
				writeFixture(t, w, `[{"name":"Owned private","ids":{"trakt":10},"privacy":"private","item_count":2}]`)
			} else {
				writeFixture(t, w, `[{"name":"Owned public","ids":{"trakt":20},"privacy":"public","item_count":0}]`)
			}
		case "/users/likes/lists":
			writeFixture(t, w, `[{"list":null},{"list":{"name":"Also liked","ids":{"trakt":10},"privacy":"private","user":{"ids":{"slug":"me"}}}},{"list":{"name":"Friend's list","ids":{"trakt":30},"privacy":"friends","item_count":4,"user":{"ids":{"slug":"friend"}}}}]`)
		case "/users/friend/lists/30":
			writeFixture(t, w, `{"name":"Friend's list","ids":{"trakt":30},"privacy":"friends","item_count":4,"updated_at":"2026-11-29T12:00:00Z","user":{"ids":{"slug":"friend"}}}`)
		case "/users/friend/lists/30/items/movie,show":
			if r.URL.Query().Get("sort_by") != "rank" {
				t.Error("list items were not requested in provider rank order")
			}
			w.Header().Set("X-Pagination-Page-Count", "2")
			w.Header().Set("X-Pagination-Limit", "2")
			w.Header().Set("X-Pagination-Item-Count", "4")
			if page == "1" {
				writeFixture(t, w, `[{"rank":1,"type":"movie","movie":{"title":"One","ids":{"tmdb":603}}},{"rank":2,"type":"episode","episode":{"ids":{"tvdb":7}}}]`)
			} else {
				writeFixture(t, w, `[{"rank":3,"type":"show","show":{"title":"Two","ids":{"tvdb":10}}},{"rank":4,"type":"movie","movie":{"title":"Three","ids":{"tmdb":604}}}]`)
			}
		default:
			t.Errorf("unexpected list request: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	server, _ := newTestServer(t, upstream)
	service := server.CustomLists()
	inventory, err := service.ListCustomLists(t.Context(), &pluginv1.WatchSyncCustomListServiceListCustomListsRequest{Context: authContext(testAccessToken)})
	if err != nil || inventory.GetFault() != nil || len(inventory.GetLists()) != 3 {
		t.Fatalf("inventory: %v %v", inventory, err)
	}
	if first := inventory.Lists[0]; first.Url != "https://trakt.tv/lists/10" || !first.Owned || !first.Private || first.Name != "Owned private" {
		t.Fatalf("owned list changed on duplicate membership: %v", first)
	}
	// A cold service resolves the durable numeric URL without discovery state.
	cold, _ := newTestServer(t, upstream)
	service = cold.CustomLists()
	request := &pluginv1.WatchSyncCustomListServiceListCustomListItemsRequest{Context: authContext(testAccessToken), ListUrl: "https://trakt.tv/lists/30", MaxItems: 2}
	first, err := service.ListCustomListItems(t.Context(), request)
	if err != nil || first.GetFault() != nil || len(first.GetItems()) != 1 || first.GetNextPageToken() == "" {
		t.Fatalf("first page: %v %v", first, err)
	}
	before := requests.Load()
	wrong := proto.Clone(request).(*pluginv1.WatchSyncCustomListServiceListCustomListItemsRequest)
	wrong.PageToken = first.NextPageToken
	wrong.MaxItems = 3
	bad, _ := service.ListCustomListItems(t.Context(), wrong)
	if bad.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST || requests.Load() != before {
		t.Fatal("token was not bound to the list limit before upstream access")
	}
	// Modified tokens and another connection cannot reuse a continuation.
	for _, mutate := range []func(*pluginv1.WatchSyncCustomListServiceListCustomListItemsRequest){
		func(r *pluginv1.WatchSyncCustomListServiceListCustomListItemsRequest) {
			r.PageToken = "X" + r.PageToken
		},
		func(r *pluginv1.WatchSyncCustomListServiceListCustomListItemsRequest) {
			r.Context = authContext("another-token")
		},
	} {
		badRequest := proto.Clone(request).(*pluginv1.WatchSyncCustomListServiceListCustomListItemsRequest)
		badRequest.PageToken = first.NextPageToken
		mutate(badRequest)
		bad, _ := service.ListCustomListItems(t.Context(), badRequest)
		if bad.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST || requests.Load() != before {
			t.Fatal("untrusted continuation caused upstream access")
		}
	}
	request.PageToken = first.NextPageToken
	// Continuations remain usable after the host restarts the plugin.
	restarted, _ := newTestServer(t, upstream)
	service = restarted.CustomLists()
	second, err := service.ListCustomListItems(t.Context(), request)
	if err != nil || second.GetFault() != nil || len(second.GetItems()) != 1 || second.GetNextPageToken() != "" || second.Items[0].Rank != 3 || second.Items[0].Media.MediaType != pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_SERIES {
		t.Fatalf("second page/cap: %v %v", second, err)
	}
}

func TestCustomListsRejectUnsafeURLsAndClassifyPrivateAccess(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path == "/users/private/lists/list" {
			w.Header().Set("X-Private-User", "true")
			w.WriteHeader(401)
			return
		}
		w.WriteHeader(401)
	}))
	defer upstream.Close()
	server, _ := newTestServer(t, upstream)
	service := server.CustomLists()
	for _, url := range []string{"https://trakt.tv.evil.invalid/lists/1", "https://trakt.tv@evil.invalid/lists/1", "http://trakt.tv/lists/1", "https://trakt.tv/users/a/lists/%2e%2e", "https://trakt.tv:443/lists/1", "https://trakt.tv/lists/0"} {
		result, _ := service.ListCustomListItems(context.Background(), &pluginv1.WatchSyncCustomListServiceListCustomListItemsRequest{Context: authContext(testAccessToken), ListUrl: url})
		if result.GetFault().GetCode() != pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST {
			t.Fatalf("unsafe URL %q: %v", url, result)
		}
	}
	if requests.Load() != 0 {
		t.Fatal("invalid list URL caused authenticated network access")
	}
	for _, tc := range []struct {
		owner string
		want  pluginv1.WatchSyncFaultCode
	}{{"private", pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMISSION_DENIED}, {"expired", pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL}} {
		result, _ := service.ListCustomListItems(t.Context(), &pluginv1.WatchSyncCustomListServiceListCustomListItemsRequest{Context: authContext(testAccessToken), ListUrl: "https://trakt.tv/users/" + tc.owner + "/lists/list"})
		if result.GetFault().GetCode() != tc.want {
			t.Fatalf("%s: %v", tc.owner, result)
		}
	}
}
