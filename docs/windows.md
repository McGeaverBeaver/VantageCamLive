# VantageCam Live for Windows: user guide

VantageCam Live turns an ordinary security camera into a 24/7 YouTube live
stream, with the weather, sponsor logos and your own messages on the picture.
This guide covers the Windows version from first install to everyday use. No
streaming or IT knowledge is needed.

**Contents**

- [What you need](#what-you-need)
- [Install](#install)
- [The setup wizard](#the-setup-wizard)
- [Finding your way around](#finding-your-way-around)
- [How to...](#how-to)
  - [Start, stop and check the stream](#start-stop-and-check-the-stream)
  - [Choose who can watch](#choose-who-can-watch)
  - [Show a message instead of the camera (scenes)](#show-a-message-instead-of-the-camera-scenes)
  - [Switch scenes automatically](#switch-scenes-automatically)
  - [Move the weather, logos and other graphics](#move-the-weather-logos-and-other-graphics)
  - [Add sponsor logos](#add-sponsor-logos)
  - [Turn on Lake Facts & Trivia](#turn-on-lake-facts--trivia)
  - [Change the sound](#change-the-sound)
  - [Choose what makes the video (encoder)](#choose-what-makes-the-video-encoder)
  - [Open the admin page from your phone](#open-the-admin-page-from-your-phone)
  - [Change your password, or reset a forgotten one](#change-your-password-or-reset-a-forgotten-one)
  - [Update to a new version](#update-to-a-new-version)
  - [Find the logs](#find-the-logs)
  - [Uninstall](#uninstall)
- [Keys: what each one unlocks](#keys-what-each-one-unlocks)
- [When something is not working](#when-something-is-not-working)
- [Where things are kept](#where-things-are-kept)

## What you need

- A PC with **Windows 10 or 11** (64-bit) that can stay switched on. The stream
  runs for as long as the PC does.
- A **network camera** on the same network (almost any camera that offers
  "RTSP" or "ONVIF": Reolink, Hikvision, Dahua, Amcrest, Axis and so on), and
  the camera's own user name and password.
- A **YouTube channel with live streaming switched on**. YouTube can take up
  to 24 hours to activate live streaming the first time, so do that a day
  ahead. See [YouTube stream key](keys.md#youtube-stream-key).
- An internet connection with enough **upload** speed. The setup wizard tells
  you how much the picture size you pick needs; roughly 10 Mbps is comfortable
  for Full HD.

A graphics card is not required. If the PC has one (NVIDIA, AMD or Intel), it
does the hard work and the processor stays cool.

## Install

1. Download the newest `VantageCamLive-Setup-….exe` from the
   [Releases page](https://github.com/McGeaverBeaver/VantageCamLive/releases)
   (open the newest release and look under **Assets**).
   - No Windows installer listed there yet? Test builds are on the
     [Windows installer builds](https://github.com/McGeaverBeaver/VantageCamLive/actions/workflows/windows-build.yml)
     page: open the newest run with a green tick and download the file under
     **Artifacts**. This needs a free GitHub account, the download is a zip
     with the installer inside, and builds are kept for 14 days.
2. Double-click the installer. Windows may say **"Windows protected your PC"**
   because the installer is new and not widely downloaded yet: press **More
   info**, then **Run anyway**. Answer **Yes** when Windows asks for
   permission.
3. Accept the licence and press **Next**. You can tick two extras:
   - **Create a desktop shortcut**
   - **Show the tray icon when I sign in to Windows** (recommended: a small
     icon near the clock that shows whether the stream service is running).
4. Press **Install**, then **Finish**. The setup wizard opens by itself.

The installer brings everything it needs. There is nothing else to download.

VantageCam Live runs as a Windows *service*. That means it starts with the PC,
keeps running when nobody is signed in, and keeps streaming when you close its
window.

## The setup wizard

The wizard has seven short steps. Everything can be changed later, by running
it again from the Start menu (**VantageCam Live setup wizard**) or from the
tray icon.

| Step | What you do |
|---|---|
| **1. Admin login** | Choose a user name and a password (at least 10 characters). You will use them every time you open VantageCam Live, so write them down. |
| **2. Camera** | Press **Search the network for cameras**, type the camera's own user name and password, then **Test the camera** to see a snapshot. Not found? Pick the brand, type the camera's IP address and press **Fill in the address**. |
| **3. YouTube** | Paste your [YouTube stream key](keys.md#youtube-stream-key) and pick a picture size. 1080p at 30 frames a second suits most cameras and connections. The wizard says how much internet upload your choice needs. |
| **4. Encoder** | Press **Test the encoders**. VantageCam Live tries each way this PC can make video and picks the best one that works. |
| **5. Who can open the admin page** | **This PC only** is the safest. Choose **My home network** if you want to check in from your phone at home. See [Open the admin page from your phone](#open-the-admin-page-from-your-phone). |
| **6. Location and extras** | Type your town so the weather and the sunset switch to night mode are right. The two keys on this step are optional. |
| **7. Ready** | Check the summary and press **Save and start streaming**. VantageCam Live restarts and the stream begins. |

Within a minute or so YouTube Studio should show the stream arriving.

## Finding your way around

Open VantageCam Live from the Start menu, the desktop shortcut or the tray
icon, and log in. The menu has five sections (on a phone they are the tabs
along the bottom):

| Section | What is there |
|---|---|
| **Home** | Is the stream running, start and stop, who can watch, a live preview, recent activity |
| **On Air** | **Scenes** (full-screen messages such as "Back soon") and **Automatic** (a timetable, and rules for who is home) |
| **Overlays** | **Layout** (where graphics sit), **Weather**, **Sponsors**, **Lake Facts** |
| **YouTube** | **Broadcasts** (what YouTube shows right now), **Main stream**, **Vertical stream**, **Sound** |
| **System** | **Health**, **Troubleshooting**, **Logs**, **Home Assistant**, **Settings** (your keys and passwords) |

The **tray icon** near the clock (it may be behind the small **^** arrow) has a
right-click menu: open VantageCam Live, run the setup wizard, see whether the
service is running, start or stop it, open the data folder, open the log, and
open this guide.

## How to...

### Start, stop and check the stream

On **Home**:

- **Start streaming** and **Stop streaming** switch the stream to YouTube on
  and off. **Restart** stops and starts it (a few seconds off air), which is
  also how a changed setting or key is picked up.
- **Preview › Start** shows the picture exactly as viewers get it, with the
  graphics on. It makes the PC work a little harder, so it switches itself off
  after two minutes when nobody is looking.
- **Recent activity** lists what the stream has been doing: starts, stops,
  camera drops and recoveries.

You do not need to keep the window open. Closing it does not stop the stream.

If the camera stops responding, viewers see a "We'll Be Right Back" screen and
the camera picture returns by itself when the camera does. If YouTube stops
receiving the stream, automatic recovery restarts it.

### Choose who can watch

On **Home** or **YouTube › Broadcasts**, press **Public**, **Unlisted** (only
people with the link) or **Private** (only you).

These buttons need the optional [YouTube sign-in](keys.md#youtube-sign-in-youtube-data-api).
Without it, set who can watch in YouTube Studio instead.

### Show a message instead of the camera (scenes)

A *scene* is a full-screen message, such as "Back soon" or "Closed for the
season", shown instead of the camera. Switching never interrupts the stream.

1. Go to **On Air › Scenes**.
2. Press **+ New scene**. Give it a name, the big text, the small text under
   it, colours, and a background picture if you like. Press **Save scene**.
3. To show it: tap the scene so it appears under **Up next**, check how it
   looks, then press **Show this now**.
4. To go back: press **Show the camera**.

Two special scenes:

- **Make this my Away scene** puts a scene on the **Away scene** shortcut on
  Home, for one-tap use.
- **Show this if the camera fails** makes a scene the one viewers see whenever
  the camera drops, even when you are not there.

### Switch scenes automatically

Go to **On Air › Automatic**. Both parts are optional.

- **Timetable:** press **+ Add a time**, choose a time of day (or sunrise or
  sunset) and what to show, then **Save timetable**. Example: show a "Good
  night" scene at 11 PM and the camera again at sunrise.
- **When people are home:** switch by who is home. This needs Home Assistant;
  see [Home Assistant token](keys.md#home-assistant-token).

If you switch by hand, your choice stays until the next time on the list.

### Move the weather, logos and other graphics

1. On **Home**, start the preview so you can see the real picture.
2. Go to **Overlays › Layout**. Drag a box to move it, or drag its corner to
   resize it.
3. Press **Save** to use the new positions the next time the stream starts, or
   **Save & update the stream now** to show viewers right away (a few seconds
   off air).

**Reset to the original layout** puts everything back.

The weather card and government weather warnings need no key; they use the
location from the setup wizard. **Overlays › Weather** shows the current
graphics and has **Update the weather now**.

### Add sponsor logos

1. Go to **Overlays › Sponsors**.
2. Pick a corner and a time of day (**Top left · day**, **Top left · night**,
   **Top right · day**, **Top right · night**).
3. Add a PNG, JPG or WebP picture (up to 15 MB). Logos with a see-through
   background look best. Several logos in one corner take turns.
4. Under **Dates & time on screen**, give a logo a start and end date if it
   should only run for a season. Outside its dates it is simply not shown, and
   it stays saved for next year.

**Download report** gives a file with how long each logo was on screen, handy
for showing a sponsor what they got.

### Turn on Lake Facts & Trivia

A small card with fact-checked facts and quiz questions about your lake.

1. Get a [Google Gemini key](keys.md#google-gemini-key-lake-facts).
2. Go to **Overlays › Lake Facts**. Paste the key, press **Save key** and
   **Test key**.
3. Type the lake's name and where it is, tick **Show the card on stream**, and
   press **Save changes**.
4. Press **Write more now** to build the library. Spending limits are further
   down the same page.

With the optional [YouTube sign-in](keys.md#youtube-sign-in-youtube-data-api)
you can also let viewers answer quizzes in the chat and show a leaderboard.

### Change the sound

Go to **YouTube › Sound** and choose **No sound**, **Sound from the camera**
or **Background music**. Changing it restarts the stream (a few seconds off
air).

For background music, put your MP3 files in the `music` folder inside the
[data folder](#where-things-are-kept) (create the folder if it is not there).
Only use music you are allowed to broadcast: YouTube mutes or blocks streams
with copyrighted songs.

### Choose what makes the video (encoder)

Before the picture is sent, it has to be squeezed into a video stream. A
graphics card does that with very little effort; without one, the processor
does it. VantageCam Live picks automatically and most people never change it.

To check or change it, go to **YouTube › Main stream › What makes the video**:

- **Test which ones work on this computer** tries each option for a few
  seconds.
- **Automatic (recommended)** uses the first that works: a graphics card
  first, then the processor.
- Or pick one yourself (**NVIDIA NVENC**, **AMD AMF**, **Intel Quick Sync** or
  **CPU (x264)**) and press **Save and switch**. The stream restarts.

If the PC is struggling (the picture stutters, or Task Manager shows the
processor near 100%), choose a smaller picture size in the setup wizard, or
update the graphics card driver and run the test again.

### Open the admin page from your phone

Out of the box, the admin page only opens on the PC itself. To use it from a
phone or laptop **at home**:

1. Run the **setup wizard** again (Start menu or tray icon) and go to **Who
   can open the admin page**.
2. Choose **My home network** and finish the wizard. It adds one Windows
   Firewall rule, limited to your own network.
3. On your phone (on the same Wi-Fi), open `http://` + the PC's address +
   `:9999`, for example `http://192.168.1.50:9999`. Log in with your admin user
   name and password, and add the page to your home screen for next time.

To find the PC's address: open Windows **Settings › Network & internet**, open
the connection's **Properties** and read **IPv4 address**. The wizard's
**Listen on** list shows the same addresses.

Tip: give the PC a fixed address in your router ("DHCP reservation"), so the
address does not change.

**From outside your home**, the wizard also offers **The internet**. Think
twice before choosing it: the page is then reachable by anyone who finds it,
protected only by your password, and the connection is not encrypted yet. A
safer way to check in from away is a private link to your home network, such
as your router's VPN or an app like Tailscale, with the **My home network**
setting.

To go back, run the wizard again and choose **This PC only**. The firewall
rule is removed.

### Change your password, or reset a forgotten one

- **You know the current password:** go to **System › Settings › Keys &
  passwords**, press **Change** next to **Admin WebUI / RTSP output password**
  and type a new one (at least 10 characters). Every other device is logged
  out and logs in again with the new password.
- **You forgot it:** follow [Reset your password](reset-password.md#windows).
  It takes a minute and has to be done on the PC itself.

After ten wrong tries, a device is blocked for ten minutes.

### Update to a new version

1. Download the newer installer, the same way as under [Install](#install).
2. Run it. It stops the stream, replaces the program and starts it again.

Your settings, keys, scenes, logos and the firewall choice are all kept. The
stream is off air for about a minute.

### Find the logs

Logs are the detailed record of what happened. They are what to send when
asking for help, and keys and passwords are hidden in them automatically.

- **In the admin page:** **System › Logs**. Choose a log and press
  **Refresh**.
- **On the PC:** right-click the tray icon and choose **Open log**, or open
  `vantagecam.log` in the [data folder](#where-things-are-kept).

### Uninstall

1. Open Windows **Settings › Apps › Installed apps**, find **VantageCam
   Live**, and choose **Uninstall** (or use **Uninstall VantageCam Live** in
   the Start menu).
2. It asks whether to also delete your settings, keys, logs and overlays.
   Choose **No** to keep them for a later install, **Yes** to remove
   everything.

The service and the firewall rules are removed either way.

## Keys: what each one unlocks

Only the camera and the YouTube stream key are needed to go live. The rest are
optional extras.

| Key | What it unlocks | Without it |
|---|---|---|
| **YouTube stream key** | Sending the stream to your channel | No stream |
| **YouTube sign-in** (YouTube Data API) | Who-can-watch buttons, the Broadcasts page, viewer counts, smarter automatic recovery, the chat quiz game | The stream and all graphics still work; you manage the broadcast in YouTube Studio |
| **Google Gemini key** | The Lake Facts & Trivia card | Everything else works |
| **Discord webhook** | Alerts when the stream drops or recovers | No alerts; the stream still recovers by itself |
| **Home Assistant token** | Switching scenes by who is home | The timetable and manual switching still work |

Step-by-step instructions for getting each one, with costs:
**[Keys guide](keys.md)**.

## When something is not working

Start with **System › Troubleshooting**. Its two buttons are safe to press at
any time: **Test the connection** checks the path from this PC to YouTube, and
**Ask YouTube** shows what YouTube sees (this one needs the YouTube sign-in).

| Problem | Things to check |
|---|---|
| **The window says "VantageCam Live is not running"** | The service may be stopped. Right-click the tray icon and choose **Start service**. If it will not start, open the log from the same menu. |
| **Home says the stream is running, but YouTube shows nothing** | Check the stream key (YouTube Studio › Go live › Stream; enter it again under **System › Settings**). Make sure live streaming is activated on the channel. Press **Test the connection** on the Troubleshooting page. |
| **"We'll Be Right Back" is showing** | VantageCam Live cannot reach the camera. Is the camera powered and on the network? Did its password or address change? Run the setup wizard's **Camera** step again. |
| **The picture stutters or YouTube warns about a low bitrate** | The PC or the internet upload cannot keep up. Run the encoder test, choose a smaller picture size in the wizard, and look at **System › Health**. |
| **No weather on the picture** | Check the town in the wizard's **Location and extras** step, then press **Update the weather now** under **Overlays › Weather**. |
| **Cannot open the page from my phone** | Phone on the same Wi-Fi? **My home network** chosen in the wizard? Use the PC's current address; it may have changed. |
| **Cannot log in** | See [Reset your password](reset-password.md#windows). |

Still stuck? [Open an issue](https://github.com/McGeaverBeaver/VantageCamLive/issues)
and attach the relevant part of the log. Never post keys or passwords.

## Where things are kept

| What | Where |
|---|---|
| The program | `C:\Program Files\VantageCam Live` |
| Your data: settings, keys, scenes, logos, logs | `C:\ProgramData\VantageCamLive` (Start menu › **VantageCam Live data folder**) |
| Settings file | `settings.env` in the data folder |
| Keys and passwords | `secrets.json` in the data folder (only administrators and VantageCam Live can open it) |
| Main log | `vantagecam.log` in the data folder |
| Background music | `music` folder in the data folder |

**Back up** by copying the whole data folder somewhere safe (it contains your
keys, so keep the copy private). **Move to another PC** by installing
VantageCam Live there, stopping the service from the tray icon, copying the
data folder over the new one as an administrator, and starting the service
again.

---

VantageCam Live is a [Cook's Bay Labs](https://cooksbaylabs.dev) project.
More guides: [docs](README.md). Technical notes for developers:
[go-rewrite.md](go-rewrite.md).
