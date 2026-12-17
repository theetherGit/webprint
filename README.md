# Webprint

A small web page for printing to a printer that is plugged into another machine.
Sign in from a phone or laptop on any network, choose a file, check the preview, print.

It is one Go program with the page built in. It does not talk to the printer itself:
it hands jobs to CUPS on the machine it runs on, so any printer CUPS can print to works.

## What it does

- Prints PDF, DOCX, DOC, JPG and PNG files (Word files are converted with LibreOffice).
- Shows the real pages before printing, including only the pages you chose.
- Copies, page ranges, one- or two-sided, orientation, colour, paper size and tray,
  limited to what the chosen printer supports.
- One password per person. The queue shows who is waiting and how many jobs each has,
  never other people's file names.
- Each person sees their own print history, with file names, and can cancel their own
  waiting jobs.
- An optional desktop helper makes it appear as a normal printer in any app's print
  dialog.
- A sheet limit per job, a lock after repeated wrong passwords, an audit log, and a
  health check.

## What you need

- A Linux machine with the printer set up in CUPS. Check with `lpstat -e`: the printer
  must be listed, and `lp -d <printer> somefile.pdf` must print.
- Docker with the compose plugin on that machine.

## Set it up

1. Unzip the files into a folder on the machine with the printer.

2. Create a file named `.env` in that folder:

   ```
   PRINT_USERS=Asha:first-password,Ravi:second-password
   WEBPRINT_BIND=0.0.0.0
   ```

   `PRINT_USERS` is explained in the next section. `WEBPRINT_BIND=0.0.0.0` lets other
   machines on your network open the page over plain http. Leave it out if you will only
   reach it through a tunnel or proxy on this machine (see "Reaching it from another
   network"): then nobody on the network can read the passwords on their way.

   For the Cancel button, also set `WEBPRINT_USER` and `WEBPRINT_UID` (see "Cancel does
   not work" below).

3. Build and start:

   ```
   docker compose up -d --build
   ```

4. Open `http://<machine>:40523` and sign in.

After about 30 seconds `docker ps` should show `(healthy)` next to `webprint`.

## Users

`PRINT_USERS` is a list of `Name:password` pairs separated by commas. Add as many as
you like.

- Signing in asks for the password only, so every password must be different. The
  password is what tells people apart.
- A password cannot contain a comma and can be at most 256 characters.
- A name is 1 to 24 letters, digits, dots, dashes or underscores. It is what other
  people see in the queue.
- The server refuses to start if two names or two passwords are the same, or if an
  entry is not `Name:password`.

To add, remove or change someone, edit `.env` and run `docker compose up -d`.
Changing a person's password signs them out everywhere.

If `PRINT_USERS` is empty, `PRINT_PASSWORD` gives one shared password with no names.

## Using it

**Print.** Choose a file, pick a printer, set copies and pages, press Print. The bar at
the bottom says what will be sent and how many sheets it will use. Above 20 sheets it
asks first.

**Pages.** "Choose pages" takes numbers and ranges such as `1-3,5`. The preview then
steps through only those pages.

**Queue.** A row of initials shows the order of everyone's jobs, with a count per
person. Several jobs in a row from one person fold into one line you can open. You see
file names only on your own jobs.

**History** (called "Your prints" on a wide screen). Your own prints with file name,
settings, printer, time and how each ended. The last 100 are shown.

**Signing in.** "Keep me signed in on this device" lasts 30 days; without it, 12 hours.
Signing out ends the session on the server too.

## Settings

Set these under `environment:` in `docker-compose.yml`, or in `.env` where the compose
file reads them from there.

| Setting | Default | What it does |
| --- | --- | --- |
| `PRINT_USERS` | none | Who may print, as `Name:password,Name:password` |
| `PRINT_PASSWORD` | none | One shared password, used only if `PRINT_USERS` is empty |
| `MAX_UPLOAD_MB` | 50 | Largest file accepted |
| `MAX_SHEETS` | 100 | Most sheets of paper one job may use; 0 means no limit. With a limit, a file whose pages can't be counted is refused |
| `CONVERT_TIMEOUT_S` | 120 | How long a Word file may take to convert |
| `LISTEN_ADDR` | `0.0.0.0:40523` | Address and port the server listens on |
| `WEBPRINT_BIND` | `127.0.0.1` | In `.env`, for Docker: the host address the port is opened on. `0.0.0.0` opens it to the network |
| `TRUSTED_PROXIES` | `127.0.0.0/8,::1/128`; in Docker also `172.16.0.0/12` | Networks whose `X-Forwarded-For` header is believed |
| `AUDIT_LOG` | `/data/audit.log` in Docker | File the audit log is appended to |
| `HISTORY_FILE` | `/data/history.json` in Docker | File the print history is kept in |
| `SESSION_FILE` | `/data/sessions.json` in Docker | File the sign-ins are kept in; without it a restart signs everyone out |
| `CUPS_SERVER` | the CUPS socket | Another CUPS to use: a socket path, host or host:port |

## Reaching it from another network

The server speaks plain HTTP on port 40523. To use it from outside the local network,
put it behind something that adds HTTPS, such as a Cloudflare Tunnel pointed at
`http://localhost:40523`.

- If the tunnel or proxy runs on the same host, leave `WEBPRINT_BIND` unset so the port
  is open to that host only. If it runs on another machine, set `WEBPRINT_BIND=0.0.0.0`.
- Wrong passwords are counted per visitor. Behind a proxy the visitor's address is the
  last one in the `X-Forwarded-For` header that is not a proxy of yours. The header is
  believed only when the proxy's own address is inside `TRUSTED_PROXIES`. If the proxy
  runs on another machine, add its address there. Otherwise every visitor looks like the
  proxy, and one person's wrong passwords lock everyone out.
- The proxy must add the visitor's address to `X-Forwarded-For`. Cloudflare Tunnel and
  Caddy do. For nginx: `proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;`
- Do not trust a network that visitors can connect from directly: they could then name
  any address they like. With `WEBPRINT_BIND=0.0.0.0` and no proxy, set
  `TRUSTED_PROXIES=127.0.0.1/32`.

## Health

- `GET /health` answers 200 when the server and CUPS both answer, and 503 with the
  reason when CUPS does not.
- The image has a Docker health check that runs `webprint -healthcheck`. See its state
  with `docker ps`, and the reason for a failure with:

  ```
  docker inspect --format '{{json .State.Health}}' webprint
  ```

- The log (`docker logs webprint`) gets one line when the connection to CUPS is lost
  and one when it is back.

Docker only marks the container unhealthy. It does not restart it.

## Logs and data

Everything kept between restarts is in the `webprint-data` volume, mounted at `/data`.

- **Audit log:** `docker exec webprint cat /data/audit.log`. One line of JSON per
  sign-in, wrong password, lockout, print and cancel, with the time, client address,
  user and file name. At 5 MB it is moved to `audit.log.1` and a new one starts.
- **Print history:** `/data/history.json`. The last 2,000 prints across all users.
- **Sign-ins:** `/data/sessions.json`. It holds no passwords and nothing that can be used
  to sign in.

The first two contain file names. Anyone who can run commands on the host can read them.

To wipe everything, run `docker compose down -v` (this removes the container and the volume), then start it again.

## Printing from a script

Send the password with the file instead of signing in. The password has to come before
the file:

```
curl -F password=first-password -F printer=Brother_HL_L2321D \
     -F copies=1 -F duplex=on -F file=@letter.pdf \
     http://<machine>:40523/print
```

Other fields: `page_mode=custom` with `pages=1-3,5`, `flip=long` or `short`,
`orientation=3` (portrait) or `4` (landscape), `color=on`. Printer names are the ones
`lpstat -e` lists. The answer is JSON; a job that takes longer than 25 seconds answers
with a `job` id to check at `/api/job/<id>`.

## Printing from any app (the desktop helper)

The helper makes the print server show up as a normal printer on a computer, so
Ctrl+P in any app can use it. It is a small background program that listens only on
that computer, takes each job from the system's print dialog, and sends it to the
server the same way the web page does. Nothing changes on the server.

Status: tested end to end on Linux. The macOS and Windows parts are written from those
systems' documented commands and compile, but have not been run. Phones keep using the
web page.

### Install

On macOS or Linux, one line installs it and starts setup:

```
curl -fsSL https://raw.githubusercontent.com/theetherGit/webprint/main/install.sh | bash
```

Setup then asks for the server address and your print password. To hand someone a line
with the address already filled in, so they are only asked for their password:

```
curl -fsSL https://raw.githubusercontent.com/theetherGit/webprint/main/install.sh | bash -s -- https://print.example.com
```

The script downloads the helper for that computer from the newest release, checks it
against the release's checksum list, puts it in `~/.local/bin`, and runs setup. It does
not use `sudo`. Setup saves the settings, sets the helper to start when you sign in,
and adds one printer per printer on the server, named `Webprint_<printer>`. Adding a
printer needs the right to manage printers; if it is refused, setup prints the command
to run with `sudo`.

| To | Run |
| --- | --- |
| Update to the newest release, keeping your settings | `webprint-helper update` |
| Remove the helper, its printers and its settings | `webprint-helper remove` |
| Install a particular release | put `WEBPRINT_VERSION=v1.2.0` before `bash` |
| Install somewhere else | put `WEBPRINT_INSTALL_DIR=/some/folder` before `bash` |

On Windows, open PowerShell as your normal user and run:

```
irm https://raw.githubusercontent.com/theetherGit/webprint/main/install.ps1 | iex
```

It does the same as the script above, and puts the helper in
`%LOCALAPPDATA%\Programs\webprint-helper`. The password shows as you type it. With the
server address filled in:

```
& ([scriptblock]::Create((irm https://raw.githubusercontent.com/theetherGit/webprint/main/install.ps1))) -Server https://print.example.com
```

If `webprint-helper` is not found as a command, use its full path, which the installer
prints. Version 1.0.0 has no `update` command and its `remove` leaves the program file
behind: run the install line again once to get the newer version.

`install.ps1` has not been run on Windows yet, so try it on one computer first. Without
it, download `webprint-helper-windows-amd64.exe` from the releases page, put it
somewhere it can stay, and run it with `setup` in a terminal.

To build it yourself instead (needs Go 1.26 or newer): `go build -o webprint-helper ./helper`,
move it somewhere permanent, and run `webprint-helper setup`.

### Publishing a release

The install line downloads from this project's GitHub releases, so the project has to
be public and have at least one release.

1. Once, replace `theetherGit/webprint` with the project's GitHub name in `install.sh`,
   `install.ps1`, `helper/update.go` and this file.
2. Tag a version and push the tag:

   ```
   git tag v1.0.0
   git push origin v1.0.0
   ```

The workflow in `.github/workflows/release.yml` then runs the tests, builds the helper
for Linux, macOS and Windows with `scripts/build-helper.sh`, and publishes the files
with their checksums. The checksums come from the same release, so they catch a damaged
download, not a tampered release. To check that a file was built by this project's
workflow: `gh attestation verify <file> --repo theetherGit/webprint`. `.gitignore` keeps `.env`, which holds the passwords, out of the
project; check it was never committed before making the project public.

### Commands

| Command | What it does |
| --- | --- |
| `webprint-helper setup` | Ask for the server and password, add the printers, start at login |
| `webprint-helper status` | Show the server, who you are signed in as, and whether the helper is running |
| `webprint-helper run` | Run the helper in this terminal (starting at login does this for you) |
| `webprint-helper update` | Replace the program with the newest release and restart it, keeping the settings |
| `webprint-helper remove` | Remove the printers, stop starting at login, delete the saved settings and the program itself |
| `webprint-helper restart` | Start the background helper again, keeping its settings |
| `webprint-helper version` | Show which release is installed |

After changing your print password on the server, run `webprint-helper setup` again.

### What to expect

- Copies, sides, paper size, colour and page ranges come from the system's print
  dialog. Two-sided is the starting choice where the printer supports it.
- The preview is the system's, not the web page's.
- A job counts as done on the computer once the server has accepted it. Follow it from
  there in the Queue on the web page, and cancel it there.
- If the server turns a job down (over the sheet limit, wrong password, server not
  reachable), the job fails on the computer and the printer stays usable. The reason is
  in a desktop notification on Linux and macOS, and in the helper's log.
- The jobs appear on the server under your name, with the document's title as the file
  name, like any other print of yours.

### Where things are kept

| System | Settings and log |
| --- | --- |
| Linux | `~/.config/webprint-helper/` |
| macOS | `~/Library/Application Support/webprint-helper/` |
| Windows | `%AppData%\webprint-helper\` |

`config.json` there holds the server address and your print password in plain text,
readable only by your account. `helper.log` is the log when started at login.

### Safety

- The helper listens on the computer itself only (port 6310), so other machines cannot
  reach it.
- It refuses anything that is not a print request from this computer's print system,
  which keeps web pages in a browser from printing through it.
- Other accounts on the same computer can reach that port. They would print as you, and
  can see your name, the server's address and the titles of your recent jobs. On a shared
  computer, do not install it.
- Printers on the server whose names have anything but letters, digits, dots, dashes,
  pluses or underscores are left out, because the names go into commands.
- Use an `https://` server address away from your own network. With `http://` the
  password and documents travel unencrypted.
- A wrong saved password is tried once and then not again until you run setup, so the
  server does not lock your address out.

## Running without Docker

Needs Go 1.26 or newer, and on the PATH: `lp`, `lpstat`, `lpoptions`, `cancel`
(cups-client), `soffice` (LibreOffice, for Word files), `pdfinfo` and `pdftoppm`
(poppler-utils, to count pages and draw the preview). Linux or macOS.

```
go build -ldflags="-s -w" -o webprint .
PRINT_USERS=Asha:first-password HISTORY_FILE=./history.json SESSION_FILE=./sessions.json ./webprint
```

Run the tests with `go test ./...`.

## When something is wrong

**The printer list is empty or says the server can't reach CUPS.**
Run `docker logs webprint` and look for "CUPS is not reachable". Check that CUPS is
running on the host (`lpstat -r`) and that `/run/cups/cups.sock` exists there. If CUPS
was restarted after the container started, restart the container too:
`docker compose restart`.

**Cancel does not work.**
CUPS lets only a job's owner cancel it, and checks the owner by user name and number.
Make a user on the host just for this:

```
sudo useradd --no-create-home --shell /usr/sbin/nologin webprint
id -u webprint
```

Put `WEBPRINT_USER=webprint` and `WEBPRINT_UID=<that number>` in `.env`, then rebuild with
`docker compose up -d --build`. Do not use your own account: it is often in the `lpadmin`
group, and the container could then change the host's printers.

If the container ran as another user before, give it the stored files:
`docker compose run --rm --user root webprint chown -R webprint /data`, then
`docker compose restart`.

**"Too many wrong passwords."**
Five wrong passwords from one address within 10 minutes lock that address for 10
minutes; a right password in between does not reset the count. 100 from everyone together
turn away, for 10 minutes, anyone who has not signed in from their address since the
server started. People already signed in are not affected. If this hits people who typed
nothing wrong, see `TRUSTED_PROXIES` above.

**A Word file fails or looks different in the preview.**
It is converted by LibreOffice, which can lay out a document differently from Word,
mostly when a font is missing. The preview shows what will be printed. Saving the
document as PDF first avoids this.

**A printer shows "Offline".**
The line under its name gives the reason CUPS reports, such as paused, out of paper or
unplugged. Jobs sent to it wait in the queue.

**The container shows `(unhealthy)`.**
The `docker inspect` command under "Health" prints the reason.

## Files

| File | What it is |
| --- | --- |
| `main.go` | The server: sign-in, uploads, preview, printing, queue, history, health |
| `ipp.go` | A small client for asking CUPS about jobs and whether it answers |
| `page.html` | The whole page: markup, styles and script |
| `assets/` | The IBM Plex Sans font files and their licence |
| `main_test.go` | Tests |
| `environ_linux.go`, `environ_other.go` | Keep the passwords from other programs on the machine |
| `helper/` | The desktop helper: a local printer that passes jobs to the server |
| `install.sh` | One-line installer for the helper on macOS and Linux |
| `install.ps1` | One-line installer for the helper on Windows |
| `scripts/build-helper.sh`, `.github/workflows/release.yml` | Build the helper for every system and publish it as a release |
| `Dockerfile`, `docker-compose.yml` | The image and how to run it |
