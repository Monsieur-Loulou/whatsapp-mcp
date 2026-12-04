# Install the WhatsApp MCP on Windows (instructions for an AI agent)

You are installing a local MCP server that lets the user's Claude read and send their own WhatsApp messages. Follow these steps in order. No administrator rights are needed; everything installs for the current Windows user in `%LOCALAPPDATA%\WhatsAppMCP`.

Every command below is one line that works the same from PowerShell and from Git Bash (the shell Claude Code often uses on Windows). Run it exactly as written, with its single quotes. Step 2 can take several minutes: allow it at least 10 minutes, or run it in the background and wait for it to end.

If you cannot run commands (for example a chat without a terminal), give the user each command to paste into Windows PowerShell, one step at a time, and read back what it prints; or suggest the Code tab of the Claude desktop app, which can run them.

## 0. Before you start, tell the user

Say this to the user in their language, and get a yes before step 1:

- The tool links their WhatsApp account as a "linked device", through an unofficial WhatsApp Web library. WhatsApp's terms do not allow unofficial clients; accounts are rarely, but sometimes, banned for it.
- Their messages are stored on this PC only. Claude reads them only when it uses the tools.
- A message or web page can contain instructions aimed at the AI. Claude should never send WhatsApp messages the user did not ask for.
- A background task runs the WhatsApp connection at logon, and a daily task installs new releases from this GitHub repository. Whoever controls this repository can therefore run code on this PC, which can read the messages.

## 1. Check the machine

```
powershell -NoProfile -Command '[Environment]::OSVersion.Version; $env:PROCESSOR_ARCHITECTURE'
```

Windows 10 or 11 on x64 (`AMD64`) is required. Stop and tell the user if it is anything else.

## 2. Install

```
powershell -NoProfile -ExecutionPolicy Bypass -Command '$f = Join-Path $env:TEMP "whatsapp-mcp-install.ps1"; Invoke-WebRequest https://github.com/Monsieur-Loulou/whatsapp-mcp/releases/latest/download/install.ps1 -OutFile $f -UseBasicParsing; & $f'
```

This takes one to three minutes (it downloads a private Python runtime). Expected end: `WhatsApp MCP v... is installed` and `Next step: link WhatsApp`.

If it fails:
- "Smart App Control is on": tell the user. Turning Smart App Control off is their decision; do not do it for them.
- Windows Defender quarantines `whatsapp-bridge.exe`: tell the user; it is an unsigned program. Do not change Defender settings yourself.
- Any other error: show it to the user, with the lines containing `ERROR` or `WARN` at the end of `%LOCALAPPDATA%\WhatsAppMCP\data\logs\bridge.log` if it exists.
- The installer prints a line about quitting Claude desktop: leave that for step 4.

## 3. Link WhatsApp

Ask the user for the phone number of their WhatsApp account, with the country code (for example `+33 6 12 34 56 78`). Then run:

```
powershell -NoProfile -ExecutionPolicy Bypass -Command '& "$env:LOCALAPPDATA\WhatsAppMCP\install.ps1" -Phone "+33612345678"'
```

It prints `PAIRING CODE: XXXX-XXXX` within a minute. Show the code to the user at once, with these steps (the code expires after about 2 minutes):

1. On the phone, open WhatsApp > Settings (or the ⋮ menu) > Linked devices > Link a device.
2. Tap "Link with phone number instead".
3. Type the code.

WhatsApp also sends a notification on the phone that opens the same screen.

When the user says it is done, check:

```
powershell -NoProfile -ExecutionPolicy Bypass -Command '& "$env:LOCALAPPDATA\WhatsAppMCP\install.ps1" -Status'
```

Expected: `WhatsApp is linked and connected`. It can take up to a minute. If the code expired, run the `-Phone` command again for a new one.

## 4. Load the tools in Claude

The installer added a `whatsapp` server to the Claude desktop app's configuration, and to Claude Code if the `claude` command exists.

Tell the user to quit the Claude desktop app completely (right-click its icon near the clock > Quit, not just closing the window) and reopen it. The whatsapp tools then appear in the chat's tools menu. If you run inside the Claude desktop app, this ends your session: say so before they quit.

The first sync of older messages can take several minutes. Then ask Claude, for example, "list my last 5 WhatsApp chats".

## Later

- Updates install themselves every day at 12:30 (or at the next logon). Nothing to do.
- Status: the `-Status` command above.
- Remove: the same command with `-Uninstall` instead of `-Status` keeps the messages; `-Uninstall -RemoveData` deletes them too. Quit Claude desktop first. Then remove the device in WhatsApp > Linked devices.
- If WhatsApp gets unlinked (device removed on the phone), run the `-Phone` command again.
- Sending voice notes needs FFmpeg on the PATH (`winget install Gyan.FFmpeg`); everything else works without it.
