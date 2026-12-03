package youtube

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Broadcast is the record the WebUI and watchdog work with (the same keys
// youtube_api.py produced, so the shared snapshot file stays compatible).
type Broadcast struct {
	ID             string  `json:"id"`
	Title          string  `json:"title"`
	Description    string  `json:"description"`
	Privacy        string  `json:"privacy"`
	Lifecycle      string  `json:"lifecycle"`
	State          string  `json:"state"` // active | upcoming | completed
	WatchURL       string  `json:"watch_url"`
	ScheduledStart *string `json:"scheduled_start"`
	ActualStart    *string `json:"actual_start"`
	ActualEnd      *string `json:"actual_end"`
	Thumbnail      *string `json:"thumbnail"`
	BoundStreamID  *string `json:"bound_stream_id"`
	MonitorStream  *bool   `json:"monitor_stream"`
	AutoStart      *bool   `json:"auto_start"`
	AutoStop       *bool   `json:"auto_stop"`
	DVR            *bool   `json:"dvr"`
	Latency        *string `json:"latency"`
	LiveChatID     *string `json:"live_chat_id"`
	// Viewers is filled in by Snapshot for an active broadcast.
	Viewers *int `json:"viewers"`
}

// Str returns *p or "".
func Str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

type apiThumb struct {
	URL string `json:"url"`
}

type apiBroadcast struct {
	ID      string `json:"id"`
	Snippet struct {
		Title              string              `json:"title"`
		Description        string              `json:"description"`
		ScheduledStartTime *string             `json:"scheduledStartTime"`
		ActualStartTime    *string             `json:"actualStartTime"`
		ActualEndTime      *string             `json:"actualEndTime"`
		Thumbnails         map[string]apiThumb `json:"thumbnails"`
		LiveChatID         *string             `json:"liveChatId"`
	} `json:"snippet"`
	Status struct {
		PrivacyStatus   string `json:"privacyStatus"`
		LifeCycleStatus string `json:"lifeCycleStatus"`
	} `json:"status"`
	ContentDetails struct {
		BoundStreamID *string `json:"boundStreamId"`
		MonitorStream *struct {
			EnableMonitorStream *bool `json:"enableMonitorStream"`
		} `json:"monitorStream"`
		EnableAutoStart   *bool   `json:"enableAutoStart"`
		EnableAutoStop    *bool   `json:"enableAutoStop"`
		EnableDvr         *bool   `json:"enableDvr"`
		LatencyPreference *string `json:"latencyPreference"`
	} `json:"contentDetails"`
}

func record(b apiBroadcast, state string) Broadcast {
	r := Broadcast{
		ID:             b.ID,
		Title:          b.Snippet.Title,
		Description:    b.Snippet.Description,
		Privacy:        b.Status.PrivacyStatus,
		Lifecycle:      b.Status.LifeCycleStatus,
		State:          state,
		WatchURL:       "https://www.youtube.com/watch?v=" + b.ID,
		ScheduledStart: b.Snippet.ScheduledStartTime,
		ActualStart:    b.Snippet.ActualStartTime,
		ActualEnd:      b.Snippet.ActualEndTime,
		BoundStreamID:  b.ContentDetails.BoundStreamID,
		AutoStart:      b.ContentDetails.EnableAutoStart,
		AutoStop:       b.ContentDetails.EnableAutoStop,
		DVR:            b.ContentDetails.EnableDvr,
		Latency:        b.ContentDetails.LatencyPreference,
		LiveChatID:     b.Snippet.LiveChatID,
	}
	if ms := b.ContentDetails.MonitorStream; ms != nil && ms.EnableMonitorStream != nil {
		v := *ms.EnableMonitorStream
		r.MonitorStream = &v
	}
	for _, size := range []string{"maxres", "standard", "high", "medium", "default"} {
		if t, ok := b.Snippet.Thumbnails[size]; ok && t.URL != "" {
			u := t.URL
			r.Thumbnail = &u
			break
		}
	}
	return r
}

type broadcastList struct {
	Items []apiBroadcast `json:"items"`
}

const broadcastParts = "id,status,snippet,contentDetails"

// ActiveBroadcast is the broadcast on air, or else the next upcoming one, or
// nil when the channel has neither.
func (c *Client) ActiveBroadcast(ctx context.Context) (*Broadcast, error) {
	main, _, err := c.ActiveBroadcasts(ctx, "")
	return main, err
}

// ActiveBroadcasts returns main (as ActiveBroadcast) and every broadcast on
// air: the 16:9 one plus, with the vertical stream on, the 9:16 one. With
// more than one on air, main is the one bound to streamKey's stream, so the
// broadcast controls never pick up the vertical broadcast by accident.
func (c *Client) ActiveBroadcasts(ctx context.Context, streamKey string) (*Broadcast, []Broadcast, error) {
	main, live, _, err := c.Broadcasts(ctx, streamKey, "", nil)
	return main, live, err
}

// Broadcasts returns the main broadcast (on air, else upcoming), every
// broadcast on air, and the broadcast bound to vertKey's stream (on air or
// upcoming; nil without a vertical key). Main is the broadcast bound to
// mainKey's stream, else the first one not bound to the vertical stream.
// healths is StreamsHealth already fetched for the keys (nil: fetch it here
// when it is needed).
func (c *Client) Broadcasts(ctx context.Context, mainKey, vertKey string, healths map[string]*Ingest) (main *Broadcast, live []Broadcast, vert *Broadcast, err error) {
	lists := map[string][]Broadcast{}
	fetch := func(status string) ([]Broadcast, error) {
		if l, ok := lists[status]; ok {
			return l, nil
		}
		var res broadcastList
		q := url.Values{"part": {broadcastParts}, "broadcastStatus": {status}, "broadcastType": {"all"}}
		if err := c.getJSON(ctx, c.api("/liveBroadcasts", q), &res); err != nil {
			return nil, err
		}
		items := make([]Broadcast, 0, len(res.Items))
		for _, b := range res.Items {
			items = append(items, record(b, status))
		}
		lists[status] = items
		return items, nil
	}
	active, err := fetch("active")
	if err != nil {
		return nil, nil, nil, err
	}
	var mainSID, vertSID string
	if len(active) > 1 || vertKey != "" {
		wanted := []string{}
		for _, k := range []string{mainKey, vertKey} {
			if k != "" {
				wanted = append(wanted, k)
			}
		}
		if healths == nil && len(wanted) > 0 {
			if healths, err = c.StreamsHealth(ctx, wanted); err != nil {
				healths, err = nil, nil
			}
		}
		if in := healths[mainKey]; mainKey != "" && in != nil {
			mainSID = in.ID
		}
		if in := healths[vertKey]; vertKey != "" && in != nil {
			vertSID = in.ID
		}
	}
	pick := func(items []Broadcast) *Broadcast {
		for i := range items {
			if mainSID != "" && Str(items[i].BoundStreamID) == mainSID {
				return &items[i]
			}
		}
		for i := range items {
			if vertSID == "" || Str(items[i].BoundStreamID) != vertSID {
				return &items[i]
			}
		}
		return nil
	}
	if m := pick(active); m != nil {
		b := *m
		main = &b
	} else {
		upcoming, err := fetch("upcoming")
		if err != nil {
			return nil, nil, nil, err
		}
		if m := pick(upcoming); m != nil {
			b := *m
			main = &b
		}
	}
	if vertSID != "" {
		for _, status := range []string{"active", "upcoming"} {
			items, err := fetch(status)
			if err != nil {
				return nil, nil, nil, err
			}
			for i := range items {
				if Str(items[i].BoundStreamID) == vertSID {
					b := items[i]
					vert = &b
					break
				}
			}
			if vert != nil {
				break
			}
		}
	}
	return main, active, vert, nil
}

// ListBroadcasts lists one broadcastStatus bucket (active|upcoming|completed).
func (c *Client) ListBroadcasts(ctx context.Context, status string, maxResults int) ([]Broadcast, error) {
	var res broadcastList
	q := url.Values{"part": {broadcastParts}, "broadcastStatus": {status}, "broadcastType": {"all"},
		"maxResults": {strconv.Itoa(maxResults)}}
	if err := c.getJSON(ctx, c.api("/liveBroadcasts", q), &res); err != nil {
		return nil, err
	}
	out := make([]Broadcast, 0, len(res.Items))
	for _, b := range res.Items {
		out = append(out, record(b, status))
	}
	return out, nil
}

// GetBroadcast is a fresh view of one broadcast, or nil when it is gone.
func (c *Client) GetBroadcast(ctx context.Context, id string) (*Broadcast, error) {
	var res broadcastList
	q := url.Values{"part": {broadcastParts}, "id": {id}}
	if err := c.getJSON(ctx, c.api("/liveBroadcasts", q), &res); err != nil {
		return nil, err
	}
	if len(res.Items) == 0 {
		return nil, nil
	}
	state := "upcoming"
	switch res.Items[0].Status.LifeCycleStatus {
	case "live", "liveStarting", "testing", "testStarting":
		state = "active"
	}
	b := record(res.Items[0], state)
	return &b, nil
}

// NewBroadcast describes a broadcast to create.
type NewBroadcast struct {
	Title, Description, Privacy string
	AutoStart, AutoStop         bool
	DVR                         *bool
	Latency                     string // normal | low | ultraLow
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// InsertBroadcast creates a broadcast ready to go live now (50 units). The
// monitor stream is off so "live" is one transition away.
func (c *Client) InsertBroadcast(ctx context.Context, nb NewBroadcast) (*Broadcast, error) {
	if !ValidPrivacy(nb.Privacy) {
		nb.Privacy = "public"
	}
	content := map[string]any{"enableAutoStart": nb.AutoStart, "enableAutoStop": nb.AutoStop,
		"monitorStream": map[string]any{"enableMonitorStream": false}}
	if nb.DVR != nil {
		content["enableDvr"] = *nb.DVR
	}
	switch nb.Latency {
	case "normal", "low", "ultraLow":
		content["latencyPreference"] = nb.Latency
	}
	payload := map[string]any{
		"snippet": map[string]any{"title": truncRunes(nb.Title, 100), "description": truncRunes(nb.Description, 5000),
			"scheduledStartTime": c.now().UTC().Format("2006-01-02T15:04:05Z")},
		"status":         map[string]any{"privacyStatus": nb.Privacy, "selfDeclaredMadeForKids": false},
		"contentDetails": content,
	}
	var res apiBroadcast
	q := url.Values{"part": {"snippet,status,contentDetails"}}
	if err := c.sendJSON(ctx, http.MethodPost, c.api("/liveBroadcasts", q), payload, 20*time.Second, &res); err != nil {
		return nil, err
	}
	b := record(res, "upcoming")
	return &b, nil
}

// BindBroadcast attaches a stream to a broadcast (50 units) - the stream-key
// dropdown in Studio.
func (c *Client) BindBroadcast(ctx context.Context, broadcastID, streamID string) (*Broadcast, error) {
	var res apiBroadcast
	q := url.Values{"id": {broadcastID}, "streamId": {streamID}, "part": {broadcastParts}}
	if err := c.sendJSON(ctx, http.MethodPost, c.api("/liveBroadcasts/bind", q), nil, 20*time.Second, &res); err != nil {
		return nil, err
	}
	b := record(res, "upcoming")
	return &b, nil
}

// SetThumbnail uploads a custom thumbnail (50 units). Channels without
// custom-thumbnail eligibility are refused by YouTube.
func (c *Client) SetThumbnail(ctx context.Context, videoID string, image []byte, ctype string) error {
	u := orDefault(c.UploadBase, DefaultUploadBase) + "/thumbnails/set?" + url.Values{"videoId": {videoID}}.Encode()
	if err := c.do(ctx, http.MethodPost, u, image, ctype, 30*time.Second, nil); err != nil {
		if ye := AsError(err); !strings.HasPrefix(ye.Message, "YouTube") {
			return c.fail("api_error", "thumbnail upload failed: "+ye.Message)
		}
		return err
	}
	return nil
}

// CopyThumbnail fetches an image (a previous broadcast's thumbnail) and sets
// it on another video.
func (c *Client) CopyThumbnail(ctx context.Context, fromURL, toVideoID string) error {
	ctx2, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx2, http.MethodGet, fromURL, nil)
	if err != nil {
		return c.fail("api_error", "thumbnail image missing or over 2MB")
	}
	req.Header.Set("User-Agent", "VantageCam")
	resp, err := c.http().Do(req)
	if err != nil {
		return c.fail("api_error", "thumbnail download failed: "+err.Error())
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20+1))
	if resp.StatusCode >= 300 || len(data) == 0 || len(data) > 2<<20 {
		return c.fail("api_error", "thumbnail image missing or over 2MB")
	}
	ctype, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	if ctype == "" {
		ctype = "image/jpeg"
	}
	return c.SetThumbnail(ctx, toVideoID, data, ctype)
}

// Transition moves a broadcast to testing, live or complete - Studio's Go
// Live / End buttons. A redundant transition counts as success. Returns the
// lifecycle YouTube reports afterwards.
func (c *Client) Transition(ctx context.Context, broadcastID, status string) (string, error) {
	switch status {
	case "testing", "live", "complete":
	default:
		return "", c.fail("bad_request", "unknown transition "+status)
	}
	var res apiBroadcast
	q := url.Values{"broadcastStatus": {status}, "id": {broadcastID}, "part": {"status"}}
	if err := c.sendJSON(ctx, http.MethodPost, c.api("/liveBroadcasts/transition", q), nil, 20*time.Second, &res); err != nil {
		msg := AsError(err).Message
		if strings.Contains(msg, "redundantTransition") || strings.Contains(strings.ToLower(msg), "redundant") {
			return status, nil
		}
		return "", err
	}
	return res.Status.LifeCycleStatus, nil
}

// SetPrivacy changes a broadcast's visibility. Only the status part is sent,
// so snippet fields of a live broadcast are never disturbed.
func (c *Client) SetPrivacy(ctx context.Context, broadcastID, privacy string) (string, error) {
	if !ValidPrivacy(privacy) {
		return "", c.fail("bad_request", "privacy must be one of "+strings.Join(PrivacyChoices, ", "))
	}
	var res apiBroadcast
	payload := map[string]any{"id": broadcastID, "status": map[string]any{"privacyStatus": privacy}}
	if err := c.sendJSON(ctx, http.MethodPut, c.api("/liveBroadcasts", url.Values{"part": {"status"}}), payload, 10*time.Second, &res); err != nil {
		return "", err
	}
	return res.Status.PrivacyStatus, nil
}

// Viewers is the concurrent viewer count, or nil when YouTube does not report
// one (it omits the field when the broadcast is not live).
func (c *Client) Viewers(ctx context.Context, videoID string) (*int, error) {
	var res struct {
		Items []struct {
			LiveStreamingDetails struct {
				ConcurrentViewers any `json:"concurrentViewers"`
			} `json:"liveStreamingDetails"`
		} `json:"items"`
	}
	q := url.Values{"part": {"liveStreamingDetails"}, "id": {videoID}}
	if err := c.getJSON(ctx, c.api("/videos", q), &res); err != nil {
		return nil, err
	}
	if len(res.Items) == 0 {
		return nil, nil
	}
	var n int
	switch v := res.Items[0].LiveStreamingDetails.ConcurrentViewers.(type) {
	case string:
		var err error
		if n, err = strconv.Atoi(v); err != nil {
			return nil, nil
		}
	case float64:
		n = int(v)
	default:
		return nil, nil
	}
	return &n, nil
}

// ViewersMany is Viewers for up to 50 videos in one call (1 unit): every id
// maps to its concurrent viewers, or nil when YouTube reports none.
func (c *Client) ViewersMany(ctx context.Context, videoIDs []string) (map[string]*int, error) {
	out := map[string]*int{}
	var ids []string
	for _, id := range videoIDs {
		if _, dup := out[id]; id != "" && !dup && len(ids) < 50 {
			out[id] = nil
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	var res struct {
		Items []struct {
			ID                   string `json:"id"`
			LiveStreamingDetails struct {
				ConcurrentViewers any `json:"concurrentViewers"`
			} `json:"liveStreamingDetails"`
		} `json:"items"`
	}
	q := url.Values{"part": {"liveStreamingDetails"}, "id": {strings.Join(ids, ",")}}
	if err := c.getJSON(ctx, c.api("/videos", q), &res); err != nil {
		return nil, err
	}
	for _, it := range res.Items {
		var n int
		switch v := it.LiveStreamingDetails.ConcurrentViewers.(type) {
		case string:
			var err error
			if n, err = strconv.Atoi(v); err != nil {
				continue
			}
		case float64:
			n = int(v)
		default:
			continue
		}
		if _, ok := out[it.ID]; ok {
			out[it.ID] = &n
		}
	}
	return out, nil
}

// ---- live chat (Lake Facts chat game) -----------------------------------

// ChatPage is a raw liveChatMessages.list answer.
type ChatPage struct {
	Items                 []map[string]any `json:"items"`
	NextPageToken         string           `json:"nextPageToken"`
	PollingIntervalMillis int              `json:"pollingIntervalMillis"`
}

// ChatMessages lists chat messages (5 units); with a page token, everything
// since that token was issued.
func (c *Client) ChatMessages(ctx context.Context, chatID, pageToken string, maxResults int) (*ChatPage, error) {
	q := url.Values{"liveChatId": {chatID}, "part": {"snippet,authorDetails"}, "maxResults": {strconv.Itoa(maxResults)}}
	if pageToken != "" {
		q.Set("pageToken", pageToken)
	}
	var res ChatPage
	if err := c.getJSON(ctx, c.api("/liveChat/messages", q), &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// SendChatMessage posts to live chat as the channel owner (50 units).
func (c *Client) SendChatMessage(ctx context.Context, chatID, text string) error {
	payload := map[string]any{"snippet": map[string]any{
		"liveChatId": chatID, "type": "textMessageEvent",
		"textMessageDetails": map[string]any{"messageText": truncRunes(text, 200)}}}
	return c.sendJSON(ctx, http.MethodPost, c.api("/liveChat/messages", url.Values{"part": {"snippet"}}), payload, 10*time.Second, nil)
}

// ---- ingest (liveStreams) ------------------------------------------------

// Ingest is YouTube's verdict on the stream behind our key.
type Ingest struct {
	ID           string   `json:"id"`
	Title        string   `json:"title"`
	StreamStatus string   `json:"stream_status"` // active | inactive | ready | created | error
	Health       string   `json:"health"`        // good | ok | bad | noData | "" when omitted
	Reasons      []string `json:"reasons"`
}

// Stream is one liveStreams entry for the diagnostics page.
type Stream struct {
	ID            string   `json:"id"`
	Title         string   `json:"title"`
	KeyMasked     string   `json:"key_masked"`
	Key           string   `json:"-"`
	Resolution    *string  `json:"resolution"`
	FrameRate     *string  `json:"frame_rate"`
	IngestionType *string  `json:"ingestion_type"`
	StreamStatus  *string  `json:"stream_status"`
	Health        *string  `json:"health"`
	IsDefault     *bool    `json:"is_default"`
	Reasons       []string `json:"reasons"`
	IsOurs        bool     `json:"is_ours"`
}

type apiStream struct {
	ID      string `json:"id"`
	Snippet struct {
		Title           string `json:"title"`
		IsDefaultStream *bool  `json:"isDefaultStream"`
	} `json:"snippet"`
	CDN struct {
		IngestionInfo struct {
			StreamName string `json:"streamName"`
		} `json:"ingestionInfo"`
		Resolution    *string `json:"resolution"`
		FrameRate     *string `json:"frameRate"`
		IngestionType *string `json:"ingestionType"`
	} `json:"cdn"`
	Status struct {
		StreamStatus *string `json:"streamStatus"`
		HealthStatus struct {
			Status              *string `json:"status"`
			ConfigurationIssues []struct {
				Reason      string `json:"reason"`
				Description string `json:"description"`
			} `json:"configurationIssues"`
		} `json:"healthStatus"`
	} `json:"status"`
}

func (s apiStream) reasons(dedupe bool) []string {
	out := []string{}
	for _, cs := range s.Status.HealthStatus.ConfigurationIssues {
		r := cs.Reason
		if r == "" {
			r = cs.Description
		}
		if dedupe {
			if r == "" || contains(out, truncRunes(r, 160)) {
				continue
			}
		}
		out = append(out, truncRunes(r, 160))
	}
	if len(out) > 5 {
		out = out[:5]
	}
	return out
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func (c *Client) streams(ctx context.Context) ([]apiStream, error) {
	var res struct {
		Items []apiStream `json:"items"`
	}
	q := url.Values{"part": {"id,snippet,cdn,status"}, "mine": {"true"}, "maxResults": {"50"}}
	if err := c.getJSON(ctx, c.api("/liveStreams", q), &res); err != nil {
		return nil, err
	}
	return res.Items, nil
}

// MaskKey shows the first and last four characters of a stream key.
func MaskKey(name string) string {
	if len(name) > 8 {
		return name[:4] + "…" + name[len(name)-4:]
	}
	return "…"
}

// ListStreams lists every stream on the channel (keys masked; Key holds the
// real one for matching and is never serialised).
func (c *Client) ListStreams(ctx context.Context) ([]Stream, error) {
	items, err := c.streams(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Stream, 0, len(items))
	for _, s := range items {
		name := s.CDN.IngestionInfo.StreamName
		out = append(out, Stream{
			ID: s.ID, Title: s.Snippet.Title, KeyMasked: MaskKey(name), Key: name,
			Resolution: s.CDN.Resolution, FrameRate: s.CDN.FrameRate, IngestionType: s.CDN.IngestionType,
			StreamStatus: s.Status.StreamStatus, Health: s.Status.HealthStatus.Status,
			IsDefault: s.Snippet.IsDefaultStream, Reasons: s.reasons(false),
		})
	}
	return out, nil
}

// StreamHealth is YouTube's own verdict on the ingest behind streamKey: is
// it receiving our data, regardless of any broadcast. nil when the key does
// not belong to this channel.
func (c *Client) StreamHealth(ctx context.Context, streamKey string) (*Ingest, error) {
	if streamKey == "" {
		return nil, nil
	}
	m, err := c.StreamsHealth(ctx, []string{streamKey})
	if err != nil {
		return nil, err
	}
	return m[streamKey], nil
}

// StreamsHealth is StreamHealth for several keys in one liveStreams call (1
// unit): every key maps to its ingest, or nil when the key does not belong
// to this channel.
func (c *Client) StreamsHealth(ctx context.Context, keys []string) (map[string]*Ingest, error) {
	out := map[string]*Ingest{}
	for _, k := range keys {
		if k != "" {
			out[k] = nil
		}
	}
	if len(out) == 0 {
		return out, nil
	}
	items, err := c.streams(ctx)
	if err != nil {
		return nil, err
	}
	for _, s := range items {
		name := s.CDN.IngestionInfo.StreamName
		if in, ok := out[name]; !ok || in != nil {
			continue
		}
		out[name] = &Ingest{ID: s.ID, Title: s.Snippet.Title, StreamStatus: Str(s.Status.StreamStatus),
			Health: Str(s.Status.HealthStatus.Status), Reasons: s.reasons(true)}
	}
	return out, nil
}

// String makes an Ingest readable in logs.
func (in *Ingest) String() string {
	if in == nil {
		return "n/a"
	}
	return fmt.Sprintf("%s/%s", orDefault(in.StreamStatus, "unknown"), orDefault(in.Health, "no health"))
}
