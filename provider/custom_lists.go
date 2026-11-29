package provider

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/proto"
)

type customListService struct {
	pluginv1.UnimplementedWatchSyncCustomListServiceServer
	server *Server
}

func (s *Server) CustomLists() pluginv1.WatchSyncCustomListServiceServer {
	return &customListService{server: s}
}

type traktCustomList struct {
	Name        string          `json:"name"`
	IDs         traktIDs        `json:"ids"`
	Privacy     string          `json:"privacy"`
	ItemCount   int             `json:"item_count"`
	UpdatedAt   string          `json:"updated_at"`
	ConvertedTo json.RawMessage `json:"converted_to"`
	User        struct {
		IDs traktIDs `json:"ids"`
	} `json:"user"`
}
type resolvedCustomList struct {
	list  traktCustomList
	owner string
	owned bool
}

func (r resolvedCustomList) url() string {
	return fmt.Sprintf("https://trakt.tv/lists/%d", r.list.IDs.Trakt)
}
func (r resolvedCustomList) path() string {
	return fmt.Sprintf("/users/%s/lists/%d", url.PathEscape(r.owner), r.list.IDs.Trakt)
}

// inventory completes both authenticated inventories before returning anything.
// Owned membership wins when the same list also appears among liked lists.
func (s *Server) customListInventory(ctx context.Context, client *apiClient, stopAt time.Time) ([]resolvedCustomList, *pluginv1.WatchSyncFault) {
	byID := map[int]resolvedCustomList{}
	for _, source := range []struct {
		path  string
		owned bool
	}{{"/users/me/lists", true}, {"/users/likes/lists", false}} {
		rows, large, refused, fault := client.fetchAll(ctx, stopAt, listing{name: "custom lists", path: source.path}, 64)
		if fault != nil {
			return nil, fault
		}
		if refused {
			return nil, rateLimitedFault(pageInterval)
		}
		if large {
			return nil, temporaryFault("The Trakt custom-list inventory is too large to read completely")
		}
		for _, row := range rows {
			var list *traktCustomList
			if source.owned {
				if json.Unmarshal(row, &list) != nil {
					return nil, temporaryFault("Trakt returned an unreadable list")
				}
			} else {
				var wrapper struct {
					List *traktCustomList `json:"list"`
				}
				if json.Unmarshal(row, &wrapper) != nil {
					return nil, temporaryFault("Trakt returned an unreadable liked list")
				}
				list = wrapper.List
			}
			if list == nil || list.IDs.Trakt <= 0 {
				continue
			}
			if _, exists := byID[list.IDs.Trakt]; exists {
				continue
			}
			owner := list.User.IDs.Slug
			if source.owned {
				owner = "me"
			}
			if !listPathSegment.MatchString(owner) {
				return nil, temporaryFault("Trakt returned no usable owner for a liked list")
			}
			byID[list.IDs.Trakt] = resolvedCustomList{list: *list, owner: owner, owned: source.owned}
		}
	}
	out := make([]resolvedCustomList, 0, len(byID))
	for _, list := range byID {
		out = append(out, list)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].list.IDs.Trakt < out[j].list.IDs.Trakt })
	return out, nil
}

func (s *customListService) ListCustomLists(ctx context.Context, req *pluginv1.WatchSyncCustomListServiceListCustomListsRequest) (*pluginv1.WatchSyncCustomListServiceListCustomListsResponse, error) {
	client, fault := s.server.authenticatedClient(req.GetContext())
	if fault != nil {
		return &pluginv1.WatchSyncCustomListServiceListCustomListsResponse{Fault: fault}, nil
	}
	ctx, cancel, stopAt := s.server.window(ctx)
	defer cancel()
	inventory, fault := s.server.customListInventory(ctx, client, stopAt)
	if fault != nil {
		return &pluginv1.WatchSyncCustomListServiceListCustomListsResponse{Fault: fault}, nil
	}
	response := &pluginv1.WatchSyncCustomListServiceListCustomListsResponse{}
	for _, row := range inventory {
		response.Lists = append(response.Lists, &pluginv1.WatchSyncCustomList{Url: row.url(), Name: row.list.Name, ItemCount: int32(min(max(0, row.list.ItemCount), 1<<31-1)), Owned: row.owned, Private: row.list.Privacy != "public", Dynamic: len(row.list.ConvertedTo) > 0 && string(row.list.ConvertedTo) != "null", MediaTypes: []pluginv1.WatchSyncMediaType{pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE, pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_SERIES}})
	}
	if proto.Size(response) > s.server.responseBytes {
		return &pluginv1.WatchSyncCustomListServiceListCustomListsResponse{Fault: temporaryFault("The Trakt list inventory exceeds the response size limit")}, nil
	}
	return response, nil
}

var listPathSegment = regexp.MustCompile(`^[A-Za-z0-9_-]{1,200}$`)

type customListAddress struct {
	id          int
	owner, slug string
}

func parseCustomListURL(raw string) (customListAddress, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.Opaque != "" {
		return customListAddress{}, fmt.Errorf("Use a Trakt HTTPS list address")
	}
	switch strings.ToLower(u.Hostname()) {
	case "trakt.tv", "www.trakt.tv", "app.trakt.tv":
	default:
		return customListAddress{}, fmt.Errorf("Use a Trakt list address")
	}
	if strings.Contains(u.EscapedPath(), "%") {
		return customListAddress{}, fmt.Errorf("Encoded list paths are not supported")
	}
	parts := strings.Split(strings.TrimSuffix(u.Path, "/"), "/")
	if len(parts) == 3 && parts[1] == "lists" {
		id, err := strconv.Atoi(parts[2])
		if err != nil || id <= 0 || strconv.Itoa(id) != parts[2] {
			return customListAddress{}, fmt.Errorf("Use a positive numeric Trakt list ID")
		}
		return customListAddress{id: id}, nil
	}
	if len(parts) == 5 && parts[1] == "users" && parts[3] == "lists" && listPathSegment.MatchString(parts[2]) && listPathSegment.MatchString(parts[4]) {
		return customListAddress{owner: parts[2], slug: parts[4]}, nil
	}
	return customListAddress{}, fmt.Errorf("Use a Trakt personal-list address")
}

func listAccessFault(status int, fault *pluginv1.WatchSyncFault) *pluginv1.WatchSyncFault {
	if status == http.StatusNotFound {
		return newFault(pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMISSION_DENIED, "The Trakt account cannot read this list, or the list no longer exists")
	}
	return fault
}

func readCustomList(ctx context.Context, client *apiClient, path string) (traktCustomList, *pluginv1.WatchSyncFault) {
	var list traktCustomList
	status, _, fault := client.do(ctx, http.MethodGet, path, nil, nil, &list)
	if fault != nil {
		return list, listAccessFault(status, fault)
	}
	if list.IDs.Trakt <= 0 {
		return list, temporaryFault("Trakt returned no usable list ID")
	}
	return list, nil
}

func (s *Server) resolveCustomList(ctx context.Context, client *apiClient, stopAt time.Time, address customListAddress) (resolvedCustomList, *pluginv1.WatchSyncFault) {
	if address.owner != "" {
		list, fault := readCustomList(ctx, client, "/users/"+url.PathEscape(address.owner)+"/lists/"+url.PathEscape(address.slug))
		return resolvedCustomList{list: list, owner: address.owner}, fault
	}
	inventory, fault := s.customListInventory(ctx, client, stopAt)
	if fault != nil {
		return resolvedCustomList{}, fault
	}
	for _, row := range inventory {
		if row.list.IDs.Trakt == address.id {
			return row, nil
		}
	}
	// Public lists need not have been liked. Private lists above were resolved
	// through authenticated inventories, never through this public-only path.
	list, fault := readCustomList(ctx, client, fmt.Sprintf("/lists/%d", address.id))
	if fault != nil {
		return resolvedCustomList{}, fault
	}
	if list.IDs.Trakt != address.id || !listPathSegment.MatchString(list.User.IDs.Slug) {
		return resolvedCustomList{}, temporaryFault("Trakt returned an unusable list owner")
	}
	return resolvedCustomList{list: list, owner: list.User.IDs.Slug}, nil
}

type customListPage struct {
	Version   int    `json:"v"`
	URL       string `json:"url"`
	Account   string `json:"account"`
	Owner     string `json:"owner"`
	ID        int    `json:"id"`
	Page      int    `json:"page"`
	Emitted   int    `json:"emitted"`
	Limit     int32  `json:"limit"`
	Count     int    `json:"count"`
	UpdatedAt string `json:"updated"`
	Expires   int64  `json:"expires"`
}

func credentialDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Bind tokens to this app and connection without process-local state, so a host
// may restart the plugin between item pages. Credential rotation starts a new read.
func (c *apiClient) customListMAC(data []byte) []byte {
	mac := hmac.New(sha256.New, []byte(c.app.clientSecret))
	mac.Write([]byte("trakt-custom-list-v1\x00"))
	mac.Write([]byte(c.token))
	mac.Write([]byte{0})
	mac.Write(data)
	return mac.Sum(nil)
}

func encodeCustomListPage(client *apiClient, page customListPage) string {
	data, _ := json.Marshal(page)
	return base64.RawURLEncoding.EncodeToString(data) + "." + base64.RawURLEncoding.EncodeToString(client.customListMAC(data))
}
func (s *Server) decodeCustomListPage(client *apiClient, token string) (customListPage, bool) {
	var page customListPage
	if len(token) > 8192 {
		return page, false
	}
	encoded, signature, ok := strings.Cut(token, ".")
	if !ok {
		return page, false
	}
	data, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return page, false
	}
	sig, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil {
		return page, false
	}
	if !hmac.Equal(client.customListMAC(data), sig) || json.Unmarshal(data, &page) != nil {
		return page, false
	}
	return page, page.Version == 1 && page.ID > 0 && listPathSegment.MatchString(page.Owner) && page.Page >= 2 && page.Page <= traktMaxPages && page.Emitted >= 0 && s.clock().Unix() < page.Expires
}

type traktCustomListItem struct {
	Rank  int        `json:"rank"`
	Type  string     `json:"type"`
	Movie traktMovie `json:"movie"`
	Show  traktShow  `json:"show"`
}

func (s *customListService) ListCustomListItems(ctx context.Context, req *pluginv1.WatchSyncCustomListServiceListCustomListItemsRequest) (*pluginv1.WatchSyncCustomListServiceListCustomListItemsResponse, error) {
	fail := func(f *pluginv1.WatchSyncFault) (*pluginv1.WatchSyncCustomListServiceListCustomListItemsResponse, error) {
		return &pluginv1.WatchSyncCustomListServiceListCustomListItemsResponse{Fault: f}, nil
	}
	address, err := parseCustomListURL(req.GetListUrl())
	if err != nil {
		return fail(invalidRequestFault(err.Error()))
	}
	if req.GetMaxItems() < 0 {
		return fail(invalidRequestFault("List item limit must be non-negative"))
	}
	client, fault := s.server.authenticatedClient(req.GetContext())
	if fault != nil {
		return fail(fault)
	}
	ctx, cancel, stopAt := s.server.window(ctx)
	defer cancel()
	page := customListPage{Version: 1, URL: req.GetListUrl(), Account: credentialDigest(client.token), Page: 1, Limit: req.GetMaxItems(), Expires: s.server.clock().Add(15 * time.Minute).Unix()}
	if req.GetPageToken() != "" {
		var ok bool
		page, ok = s.server.decodeCustomListPage(client, req.GetPageToken())
		if !ok || page.URL != req.GetListUrl() || page.Limit != req.GetMaxItems() || page.Account != credentialDigest(client.token) {
			return fail(invalidRequestFault("Invalid or expired Trakt list page token"))
		}
	} else {
		resolved, fault := s.server.resolveCustomList(ctx, client, stopAt, address)
		if fault != nil {
			return fail(fault)
		}
		page.ID, page.Owner = resolved.list.IDs.Trakt, resolved.owner
	}
	path := fmt.Sprintf("/users/%s/lists/%d", url.PathEscape(page.Owner), page.ID)
	meta, fault := readCustomList(ctx, client, path)
	if fault != nil {
		return fail(fault)
	}
	if meta.IDs.Trakt != page.ID {
		return fail(temporaryFault("Trakt returned a different list"))
	}
	if page.Page > 1 && page.UpdatedAt != "" && meta.UpdatedAt != page.UpdatedAt {
		return fail(temporaryFault("The Trakt list changed during import; start again"))
	}
	page.UpdatedAt = meta.UpdatedAt
	rows, header, _, fault := client.readPage(ctx, stopAt, listing{name: "custom list items", path: path + "/items/movie,show", query: url.Values{"sort_by": {"rank"}, "sort_how": {"asc"}}}, page.Page)
	if fault != nil {
		return fail(listAccessFault(0, fault))
	}
	if count, ok := positiveHeaderInt(header, "X-Pagination-Item-Count"); ok {
		if page.Page > 1 && page.Count != 0 && page.Count != count {
			return fail(temporaryFault("The Trakt list changed during import; start again"))
		}
		page.Count = count
	}
	response := &pluginv1.WatchSyncCustomListServiceListCustomListItemsResponse{}
	for _, raw := range rows {
		var item traktCustomListItem
		if json.Unmarshal(raw, &item) != nil {
			return fail(temporaryFault("Trakt returned an unreadable list item"))
		}
		var media *pluginv1.WatchSyncMedia
		switch item.Type {
		case "movie":
			media = movieMedia(item.Movie)
		case "show":
			media = showMedia(item.Show)
		default:
			continue
		}
		if len(media.GetExternalIds()) == 0 {
			continue
		}
		if page.Limit > 0 && page.Emitted >= int(page.Limit) {
			break
		}
		response.Items = append(response.Items, &pluginv1.WatchSyncCustomListItem{Media: media, Rank: int32(min(max(item.Rank, 0), 1<<31-1))})
		page.Emitted++
	}
	if !(page.Limit > 0 && page.Emitted >= int(page.Limit)) && !lastTraktPage(header, page.Page, len(rows)) {
		if page.Page >= traktMaxPages {
			return fail(temporaryFault("The Trakt list did not end within the page limit"))
		}
		page.Page++
		response.NextPageToken = encodeCustomListPage(client, page)
	}
	if proto.Size(response) > s.server.responseBytes {
		return fail(temporaryFault("The Trakt list page exceeds the response size limit"))
	}
	return response, nil
}
