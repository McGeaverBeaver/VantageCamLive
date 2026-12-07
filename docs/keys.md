# Keys guide: what each key is for and how to get it

A "key" is a password that lets VantageCam Live use somebody else's service,
such as YouTube or Google's AI. This page lists every key VantageCam Live can
use, what it switches on, what still works without it, and how to get it
step by step.

**You only need two things to go live: your camera and a YouTube stream key.**
Everything else on this page is optional and can be added any time.

The steps are written for the Windows version. Linux and Docker differ only in
where a *setting* is typed in; see [Where settings go](#where-settings-go).

## At a glance

| Key | Needed? | What it switches on | Cost |
|---|---|---|---|
| [Camera address](#camera-address) | **Yes** | The picture | Free |
| [YouTube stream key](#youtube-stream-key) | **Yes** | Sending the stream to YouTube | Free |
| [YouTube sign-in](#youtube-sign-in-youtube-data-api) (YouTube Data API) | Optional | "Who can watch" buttons, the Broadcasts page, viewer counts, smarter automatic recovery, the chat quiz game | Free |
| [Google Gemini key](#google-gemini-key-lake-facts) | Optional | The Lake Facts & Trivia card | Pay as you go, usually a few dollars to build the library, with limits you set |
| [Discord webhook](#discord-webhook-alerts) | Optional | Alerts on your phone when the stream drops or recovers | Free |
| [Home Assistant token](#home-assistant-token) | Optional | Switching scenes by who is home, events in Home Assistant | Free |
| [Vertical stream key](#vertical-stream-key) | Optional | A second, tall stream for phones | Free |
| [Other keys](#other-keys) | Optional | Streaming to other sites, MQTT, protecting the sound controls | Free |

**No key needed at all** for: the weather card and government weather
warnings, day and night switching at sunrise and sunset, sponsor logos, scenes
such as "Back soon", the timetable, the "We'll Be Right Back" screen when the
camera drops, the live preview, and the layout editor.

## Where keys go

Almost every key is typed into the admin page:

1. Open VantageCam Live and go to **System › Settings**.
2. Under **Keys & passwords**, find the key and press **Set** (or **Change**
   if one is already saved).
3. Paste the key and save.

For safety a saved key is never shown again, not even to you. If you lose
track of one, get a fresh one from the service and press **Change**.

Three keys can also be typed in during the setup wizard: the camera address,
the YouTube stream key and (on the last step) the Gemini key and Discord
webhook.

## Where settings go

A few things on this page are plain *settings*, not secrets (for example the
YouTube client ID). They live in a small text file.

**Windows**

1. Open the Start menu, type **Notepad**, right-click it and choose
   **Run as administrator**.
2. Choose **File › Open**, paste `C:\ProgramData\VantageCamLive\settings.env`
   into the file name box and press **Open**.
3. Add the setting on a line of its own, like `NAME=value`, with no spaces
   around the `=`. Save.
4. Restart VantageCam Live so it reads the file: right-click the VantageCam
   Live icon near the clock, choose **Stop service**, wait a few seconds, then
   **Start service**. The stream is off air for a few seconds while it restarts.

**Linux and Raspberry Pi:** the same file is
`/var/lib/vantagecamlive/settings.env` (edit it with `sudo nano`), then run
`vantagecam restart`.

**Docker and Unraid:** add the setting as a container variable with the same
name (in Unraid: the container's Edit page), then apply.

---

## Camera address

**What it is:** the address VantageCam Live uses to pull video from your
camera (an "RTSP address"), including the camera's own user name and password.

**How to get it:** you normally do not have to. The setup wizard's **Camera**
step searches your network, asks for the camera's user name and password, and
works the address out. If your camera is not found, pick its brand from the
list and type the camera's IP address, or look up "RTSP URL" in the camera's
manual.

**Change it later:** run the setup wizard again (Start menu ›
**VantageCam Live setup wizard**), or use **System › Settings › Keys &
passwords › Camera RTSP URL**.

## YouTube stream key

**What it is:** the key that tells YouTube "this video belongs to my channel".
Anyone who has it can stream to your channel, so treat it like a password.

**Before the first time:** YouTube only lets verified channels go live.
Verifying takes a phone number, and after you switch live streaming on,
YouTube can take up to 24 hours to activate it. Do this a day ahead:
[YouTube's own instructions](https://support.google.com/youtube/answer/2474026).

**How to get it**

1. Go to [studio.youtube.com](https://studio.youtube.com) and sign in to the
   channel you want to stream on.
2. Press **Create** (top right), then **Go live**.
3. Choose the **Stream** tab on the left.
4. Under **Stream key**, press **Copy**.

**Where it goes:** the **YouTube** step of the setup wizard, or **System ›
Settings › Keys & passwords › YouTube stream key**. A changed key is used the
next time the stream starts (press **Restart** on Home).

**Tips**

- For a camera that runs all day, set the stream's latency and "Enable DVR" in
  YouTube Studio once; they stay with the key.
- If the key ever leaks, press **Reset** next to it in YouTube Studio and
  enter the new one here.

## YouTube sign-in (YouTube Data API)

**What it is:** permission for VantageCam Live to look at, and manage, your
live broadcast on YouTube. The stream key only lets it *send* video; this lets
it *talk* to YouTube about your channel.

**What it switches on**

- The **Who can watch** buttons (Public, Unlisted, Private) on Home and on
  **YouTube › Broadcasts**.
- The **Broadcasts** page: whether YouTube is live, how many people are
  watching, and the link to share.
- Smarter **automatic recovery**: VantageCam Live can ask YouTube whether it
  is really receiving the stream, and make the broadcast public again after
  an outage.
- **System › Troubleshooting › Ask YouTube**.
- The Lake Facts **chat quiz game** (viewers answer A, B, C or D in the chat)
  and the leaderboard.

**What works without it:** the stream itself and everything on it: weather,
sponsors, scenes, Lake Facts cards. You simply set who can watch in YouTube
Studio instead, and the pages above say that YouTube is not connected.

**Cost:** free. Google gives every project 10,000 "units" a day and VantageCam
Live normally uses a few thousand.

Setting it up takes about 15 minutes, once. You will end up with three values:
a **client ID**, a **client secret** and a **refresh token**. Google changes
the look of these screens from time to time, so a button may sit in a slightly
different place than described.

### Part 1: create your own Google project

1. Go to the [Google Cloud Console](https://console.cloud.google.com/) and
   sign in with a Google account (the one that owns the YouTube channel is
   simplest).
2. At the top, open the project list and choose **New project**. Name it
   "VantageCam" and press **Create**. Make sure it is the selected project.
3. Open the menu (top left) and go to **APIs & Services › Library**. Search
   for **YouTube Data API v3**, open it and press **Enable**.
4. Go to **APIs & Services › OAuth consent screen** (Google now calls this
   area **Google Auth Platform**) and press **Get started**:
   - App name: "VantageCam". Support email: your own.
   - Audience: **External**.
   - Contact email: your own. Agree and press **Create**.
5. Open **Audience**. Under **Test users**, add your own Google address. Then
   press **Publish app** and confirm, so the status reads **In production**.
   - Why: while the status is "Testing", Google cancels the sign-in **every 7
     days** and the YouTube features stop until you repeat Part 2.
   - You do **not** need Google's "verification". The app is only for you.
   - If **Publish app** is greyed out, fill in every field on the **Branding**
     page and try again. If it stays greyed out, everything still works in
     Testing; you only have to repeat Part 2 each week.
6. Open **Clients** and press **Create client**:
   - Application type: **Web application**. Name: "VantageCam".
   - Under **Authorized redirect URIs**, add exactly
     `https://developers.google.com/oauthplayground`
   - Press **Create**. Copy the **Client ID** and the **Client secret** and
     keep them somewhere safe for the next part.

### Part 2: get the refresh token

1. Open the [OAuth 2.0 Playground](https://developers.google.com/oauthplayground).
2. Press the **gear** (top right), tick **Use your own OAuth credentials**,
   paste your Client ID and Client secret, and close the panel.
3. On the left under **Step 1**, find the box **Input your own scopes**, paste
   `https://www.googleapis.com/auth/youtube` and press **Authorize APIs**.
4. Choose your Google account and then **the YouTube channel you stream on**.
   Google warns that it "hasn't verified this app". That is expected, because
   the app is yours: press **Advanced**, then **Go to VantageCam (unsafe)**,
   then **Allow**.
5. Back in the Playground, under **Step 2**, press **Exchange authorization
   code for tokens**. Copy the **Refresh token**.

### Part 3: put the three values into VantageCam Live

1. **Client ID** is a setting. Add this line to `settings.env` as described
   under [Where settings go](#where-settings-go) (do not restart yet):

   ```
   YOUTUBE_CLIENT_ID=1234567890-abcdefg.apps.googleusercontent.com
   ```

2. **Client secret** and **refresh token** are keys. In the admin page go to
   **System › Settings › Keys & passwords** and press **Set** next to
   **YouTube OAuth client secret** and **YouTube OAuth refresh token**.
3. Restart VantageCam Live (tray icon: **Stop service**, then **Start
   service**).
4. Check it: open **System › Troubleshooting** and press **Ask YouTube**, or
   open **YouTube › Broadcasts**. Your broadcast should be listed.

### If it stops working later

| What you see | Likely cause | Fix |
|---|---|---|
| Worked for a week, then "The YouTube refresh token has expired or been revoked" | The Google project is still in **Testing** | Part 1 step 5, then repeat Part 2 and enter the new refresh token |
| "YouTube API is not configured" | One of the three values is missing, or the service was not restarted | Part 3 |
| "YouTube API credentials rejected" | The client ID or client secret was mistyped | Part 3, steps 1 and 2 |
| A message about quota | The day's 10,000 units are used up (usually by the chat game) | It resets at midnight Pacific time. Lower the game's daily allowance under **Overlays › Lake Facts › Chat game** |
| The wrong channel shows | A different channel was chosen in Part 2 step 4 | Repeat Part 2 and choose the right channel |

## Google Gemini key (Lake Facts)

**What it is:** a key for Google's Gemini AI, which writes the facts and quiz
questions for the **Lake Facts & Trivia** card and double-checks each one with
a Google search before it is saved.

**What works without it:** everything except that card.

**Cost:** pay as you go, billed by Google. VantageCam Live builds a library of
facts once and reuses it, so the cost is mostly a one-time few dollars, with a
small top-up when you ask for fresh facts. You set a daily limit and an
all-time limit under **Overlays › Lake Facts › Spending**, and the AI is never
called once a limit is reached.

**How to get it**

1. Go to [aistudio.google.com/api-keys](https://aistudio.google.com/api-keys)
   and sign in with a Google account.
2. Press **Create API key**. If it asks for a project, let it create a new
   one. (It does not have to be the YouTube project above.)
3. Switch on **billing** for that project when asked. Without billing the key
   works, but the fact-checking searches do not, and no facts are kept.
4. Copy the key.

**Where it goes:** **Overlays › Lake Facts › Google Gemini key**, then **Save
key** and **Test key**. It works straight away, with no restart. Then fill in
your lake's name, tick **Show the card on stream** and save.

## Discord webhook (alerts)

**What it is:** a private web address that lets VantageCam Live post a message
in one of your Discord channels.

**What it switches on:** a message when the stream goes offline, when it
recovers, when the camera cannot be reached, and when YouTube reports a
problem.

**How to get it**

1. In Discord, open your server's menu and choose **Server Settings ›
   Integrations › Webhooks**.
2. Press **New Webhook**, pick the channel the alerts should go to, and press
   **Copy Webhook URL**.

**Where it goes:** the last step of the setup wizard, or **System › Settings ›
Keys & passwords › Discord webhook URL**. Restart VantageCam Live afterwards.

## Home Assistant token

**What it is:** permission for VantageCam Live to read who is home from your
Home Assistant smart-home system, and to send it events.

**What it switches on:** the rules under **On Air › Automatic › When people
are home** (for example: show the Away scene when everyone has left), and
events such as "camera down" that Home Assistant can turn into phone alerts.

**How to get it**

1. In Home Assistant, press your name (bottom left) and open the **Security**
   tab.
2. Under **Long-lived access tokens**, press **Create token**, name it
   "VantageCam" and copy it. It is shown only once.

**Where it goes**

1. The address of your Home Assistant is a setting. Add it to `settings.env`
   ([Where settings go](#where-settings-go)):

   ```
   HA_URL=http://homeassistant.local:8123
   ```

2. The token is a key: **System › Settings › Keys & passwords › Home Assistant
   token**.
3. Restart VantageCam Live, then check **System › Home Assistant › Test the
   connection**.

## Vertical stream key

**What it is:** a second YouTube stream key, for a tall (9:16) copy of the
stream made for phones. It goes to its own YouTube broadcast.

**How to get it:** in YouTube Studio's **Go live › Stream** tab, open the
stream key drop-down, choose **Create new stream key**, name it "Vertical" and
copy it. Then enter it under **YouTube › Vertical stream**.

> The vertical stream is available in the Docker version today. In the Windows
> and Linux versions the page is there, but the tall stream itself is still
> being built.

## Other keys

These are for special setups. Most people never need them.

| Key (name under Keys & passwords) | What it is for | Where to get it |
|---|---|---|
| **Simulcast URLs (with keys)** | Send the same stream to other sites, such as Facebook or Twitch, at the same time | Each site's "stream settings" page gives a server address and a stream key. Join them as `rtmp://server/app/key`; separate several with commas |
| **MQTT password** | Publish health figures and take commands over MQTT (used by some smart-home setups) | Your MQTT server. The server address and user name are the settings `MQTT_HOST` and `MQTT_USER` |
| **Audio API key** | Protects the sound remote control (port 9998) when you open it to other devices | Make one up: any long random text |
| **Admin WebUI / RTSP output password** | The admin page password | You chose it in the setup wizard. Forgotten? See [Reset your password](reset-password.md) |

## Keeping keys safe

- Keys are stored in one file that only VantageCam Live and the computer's
  administrators can open. They are never shown in the admin page, the logs or
  to other programs.
- The **Logs** page hides keys automatically, so it is safe to copy a log when
  asking for help.
- Never paste a key into an email, a chat or a GitHub issue. If one gets out,
  replace it at the service it came from (reset the stream key in YouTube
  Studio, delete the Gemini key in AI Studio, delete the Discord webhook) and
  enter the new one.

---

VantageCam Live is a [Cook's Bay Labs](https://cooksbaylabs.dev) project.
More guides: [docs](README.md).
