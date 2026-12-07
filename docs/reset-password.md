# Reset your password

Forgot the password for the VantageCam Live admin page? You can set a new one in
about a minute. There is no "email me a link" button, on purpose: the password
can only be changed **on the computer that runs VantageCam Live**, by someone
who is allowed to manage that computer. Nobody on the internet can do it.

Pick the section for your install:

- [Windows](#windows)
- [Linux and Raspberry Pi](#linux)
- [Docker and Unraid](#docker)
- [Forgot the user name?](#forgot-the-user-name)
- [Still cannot log in?](#still-cannot-log-in)

Good to know, for every install:

- The new password works **straight away**. Nothing needs restarting and the
  stream is not interrupted.
- Every phone and computer that was logged in is logged out and has to log in
  again with the new password.
- Choose at least 10 characters. Plain letters, numbers and symbols are the
  safest choice (accented letters and emoji can get changed on the way in).

## Windows

1. Sit at the PC that runs VantageCam Live.
2. Right-click the **Start** button and choose **Terminal (Admin)**. On
   Windows 10 it is called **Windows PowerShell (Admin)**. Answer **Yes** when
   Windows asks for permission.
3. Copy this line, paste it into the window and press **Enter**:

   ```powershell
   Read-Host "New password" | & "C:\Program Files\VantageCam Live\vantagecam.exe" secrets set admin_pass
   ```

4. It asks `New password:`. Type the new password and press **Enter**. (You can
   see what you type, so check nobody is looking over your shoulder.)
5. It answers `admin_pass saved` with the number of characters. Done: go back
   to the login page and use the new password.

If something else happens:

| You see | What to do |
|---|---|
| `Access is denied` | The window is not an administrator window. Close it and repeat step 2. |
| `The term ... is not recognized` or `cannot find the path` | VantageCam Live was installed in a different folder. Replace the part in quotes with the path to `vantagecam.exe` in your install folder. |
| `error: admin_pass: has leading or trailing whitespace` | The password started or ended with a space. Run the line again without it. |

Why an administrator window? Passwords and keys are kept in
`C:\ProgramData\VantageCamLive\secrets.json`, and Windows only lets
administrators and VantageCam Live itself open that file.

## Linux

For installs made with the one-command installer (Raspberry Pi and Linux PCs).

1. Open a terminal on the machine (or connect to it with SSH).
2. Run:

   ```bash
   sudo vantagecam secrets set admin_pass
   ```

3. If it asks for your Linux password, type that first and press **Enter**.
4. Now type the **new VantageCam Live password**, press **Enter**, then press
   **Ctrl+D**. Nothing is asked on screen for this step; the cursor just waits.
5. It answers `admin_pass saved`. Done.

## Docker

For the Docker image, including Unraid. The password lives in `secrets.json`
in the container's config folder (on Unraid normally
`/mnt/user/appdata/vantagecam/secrets.json`).

**Easiest: change it in the file.** Open `secrets.json` on the host with a text
editor (as root, for example `nano /mnt/user/appdata/vantagecam/secrets.json`),
find the `"admin_pass"` line and type a new password between the quotes:

```json
"admin_pass": "your-new-password",
```

Keep the quotes and the comma, do not use `"` or `\` inside the password, and
save. If you never chose a password, this is also where to read the one that
was made for you on the first start.

**Or use a command** (the container must be running; replace `VantageCamLive`
with your container's name if it differs):

```bash
docker exec -i -u "$(docker exec VantageCamLive stat -c '%u:%g' /config/secrets.json)" \
  VantageCamLive python3 /secrets_store.py set admin_pass
```

Type the new password, press **Enter**, then **Ctrl+D**. It answers
`admin_pass saved`.

Two special cases:

- **The password comes from a Docker secret** (a file under `/run/secrets`, or
  an `ADMIN_PASS_FILE` variable): change that file instead and restart the
  container. The admin page shows such a password as read-only.
- **`ADMIN_PASS` is still set as a container variable** (older setups): the
  steps above still work, and an unchanged old variable does not undo them.
  It is tidier to delete the variable from the template afterwards.

## Forgot the user name?

The user name is not secret, so it is easy to look up:

- **Windows:** open the Start menu, choose **VantageCam Live data folder** and
  open `settings.env` with Notepad. Look for the line that starts with
  `ADMIN_USER=`.
- **Linux:** run `grep ADMIN_USER /var/lib/vantagecamlive/settings.env`.
- **Docker:** it is the `ADMIN_USER` variable of the container (in Unraid, on
  the container's Edit page).

If there is no such line or variable, the user name is `cam_admin`.

## Still cannot log in?

- **"Too many wrong logins"**: after ten wrong tries from one device, that device
  is blocked for ten minutes. Wait, then try once with the new password.
- **Caps Lock**, and a phone's keyboard adding a space or a capital letter, are
  the usual causes of "wrong user name or password". Use **Show** next to the
  password box to check what you typed.
- The user name must match too. See [Forgot the user name?](#forgot-the-user-name)
- Still stuck: [open an issue](https://github.com/McGeaverBeaver/VantageCamLive/issues)
  and say which install you have (Windows, Linux or Docker). Never post your
  password or keys.

---

VantageCam Live is a [Cook's Bay Labs](https://cooksbaylabs.dev) project.
More guides: [docs](README.md).
