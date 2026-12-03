package watchdog

import (
	"strings"

	"github.com/McGeaverBeaver/VantageCamLive/internal/notify"
)

type alertText struct{ title, message string }

const oauthSteps = "1. Go to [OAuth Playground](https://developers.google.com/oauthplayground)\n"

func alertCatalog(kind, d string) (alertText, bool) {
	block := "```" + d + "```"
	m := map[string]alertText{
		"token_expired": {"[ERROR] YouTube API Token Expired",
			"**Your YouTube refresh token has expired!**\n\n" +
				"The watchdog cannot set streams to PUBLIC until you regenerate it.\n\n" +
				"**To fix:**\n" + oauthSteps +
				"2. Use your OAuth credentials\n" +
				"3. Authorize scope: `https://www.googleapis.com/auth/youtube`\n" +
				"4. Copy the new Refresh Token\n" +
				"5. Update `YOUTUBE_REFRESH_TOKEN` in your settings\n\n" + block},
		"invalid_credentials": {"[ERROR] YouTube API Credentials Invalid",
			"**Your YouTube API credentials are invalid!**\n\n" +
				"Check that `YOUTUBE_CLIENT_ID` and `YOUTUBE_CLIENT_SECRET` are correct.\n\n" + block},
		"insufficient_scope": {"[WARNING] YouTube API Scope Error",
			"**Your refresh token has insufficient permissions!**\n\n" +
				"The token was generated with read-only scope.\n\n" +
				"**To fix:**\n" + oauthSteps +
				"2. Enter scope manually: `https://www.googleapis.com/auth/youtube`\n" +
				"3. Regenerate and update your refresh token\n\n" + block},
		"api_error": {"[ERROR] YouTube API Error",
			"**An error occurred with the YouTube API:**\n\n" + block},
		"stream_offline": {"[WARNING] Stream Went Offline",
			"**Your YouTube stream went offline!**\n\n" +
				"The watchdog is attempting to recover the stream.\n\n" + block},
		"stream_recovered": {"[OK] Stream Recovered",
			"**Your YouTube stream is back online!**\n\n" + block},
		"rtsp_down": {"[ERROR] RTSP Source Unreachable",
			"**The camera RTSP source is unreachable!**\n\n" +
				"The watchdog will wait for the source to come back online before attempting recovery.\n\n" + block},
		"rtsp_recovered": {"[OK] RTSP Source Recovered",
			"**The camera RTSP source is back online!**\n\n" +
				"Proceeding with stream recovery.\n\n" + block},
		"broadcast_not_live": {"[WARNING] YouTube Is Receiving The Stream But Nothing Is Live",
			"**YouTube reports the ingest as healthy, yet no broadcast is live.**\n\n" +
				"A cold restart (stop, wait for YouTube to see the stream end, start) did " +
				"not bring a broadcast up, so the watchdog is standing by and will try " +
				"another one later. Check YouTube Studio: the stream key needs a " +
				"broadcast bound to it with **auto-start enabled**, or press **Go Live**.\n\n" + block},
		"go_live": {"[INFO] Pressing Go Live Through The API",
			"**YouTube is receiving the stream and has a broadcast ready, but is not starting it.**\n\n" +
				"This is the \"Preparing stream\" state in Studio. The watchdog is transitioning the " +
				"broadcast to live through the API - the same thing as pressing Go Live.\n\n" + block},
		"broadcast_created": {"[INFO] Created A Broadcast Through The API",
			"**YouTube was receiving the stream but had no broadcast for it, and a cold restart " +
				"did not make it create one.**\n\n" +
				"The watchdog created a broadcast itself, bound the stream to it and is taking it live.\n\n" + block},
		"cold_restart": {"[INFO] Cold Restart - Waiting For YouTube To Release The Stream",
			"**YouTube is receiving the stream but no broadcast is live.**\n\n" +
				"This happens after a dropped connection: the encoder reconnects before " +
				"YouTube has marked the stream inactive, so auto-start never fires. The " +
				"watchdog is stopping the encoder, waiting for YouTube to see the stream " +
				"end, then starting it again.\n\n" + block},
		"restarts_not_helping": {"[WARNING] Watchdog Standing By - Restarts Are Not Helping",
			"**Repeated encoder restarts did not bring the stream back.**\n\n" +
				"The encoder is running and producing frames, so the problem is not here. " +
				"The watchdog will not restart a healthy encoder again until the stream " +
				"goes live, the encoder itself stalls, or you press Stop/Start.\n\n" + block},
	}
	a, ok := m[kind]
	return a, ok
}

// alert sends one of the catalogued Discord alerts.
func (w *Watchdog) alert(kind, details string) {
	a, ok := alertCatalog(kind, details)
	if !ok {
		a = alertText{"[ALERT] VantageCam Alert", details}
	}
	color := notify.Red
	switch {
	case strings.Contains(kind, "recovered"):
		color = notify.Green
	case strings.Contains(kind, "scope") || kind == "stream_offline" || kind == "cold_restart" ||
		kind == "go_live" || kind == "broadcast_created":
		color = notify.Yellow
	}
	w.discord(a.title, a.message, color, true)
}

func (w *Watchdog) discord(title, message string, color int, mention bool) bool {
	if w.Discord == nil {
		return false
	}
	return w.Discord.Send(title, message, color, mention)
}
