# WhatsApp Locale for Codex

A community plugin for Codex on Windows. Use your personal WhatsApp account to find synced chats, read messages and attachments, and prepare text replies. Sending starts in approval mode. Review and approve outgoing messages in the local dashboard.

This independent project uses an unofficial WhatsApp connection. WhatsApp changes can affect pairing and sync. Check the [WhatsApp terms that apply to you](https://www.whatsapp.com/legal/) before using it. Availability is limited to local Codex sessions on the Windows PC running the bridge.

## Install

You need Windows x64, the Codex desktop app, the [Codex CLI](https://developers.openai.com/codex/cli) available as `codex`, and [Go 1.26 or later](https://go.dev/dl/). The first build downloads Go dependencies. Keep the extracted or cloned repository in a folder you can leave in place.

From PowerShell in the repository root, run:

```powershell
.\Build.cmd
codex plugin marketplace add (Get-Location).Path
codex plugin add whatsapp-locale@whatsapp-locale-codex
```

Wait for the build to complete successfully before installing. Restart the desktop app if its plugin list has already been loaded.

## Link your account

1. Run **Avvia WhatsApp.cmd** and leave its window open.
2. On your phone, open **WhatsApp → Linked devices → Link a device**. Scan the QR code in the console. If it expires, open the [local dashboard](http://127.0.0.1:48761/dashboard/), use the password shown in the console and choose **Show QR code**.
3. Open a new local Codex chat and select **WhatsApp Locale**. Try “Show the five most recent synced WhatsApp chats.”

To read an attachment, ask Codex to read the attachment from the appropriate chat. The plugin downloads it locally, where Codex can open it with a reader for that format. The available history and attachments depend on what WhatsApp syncs to the linked device.

To send a reply, ask Codex to draft it and authorize it to queue the text. In the local dashboard, open **Approvals**, verify the recipient and text, and approve the send.

## Data and removal

The bridge listens on `127.0.0.1:48761`. Pairing state, synced chats and downloaded attachments are stored in `%LOCALAPPDATA%\WhatsAppLocaleCodex`. When Codex reads a chat or attachment, the requested content may enter the Codex conversation.

To revoke access, remove the device in WhatsApp under **Linked devices** and close the bridge. To remove the plugin from Codex:

```powershell
codex plugin remove whatsapp-locale@whatsapp-locale-codex
codex plugin marketplace remove whatsapp-locale-codex
```

To erase any remaining local data, remove the local data folder after shutting down the bridge.

## Source and licenses

This source distribution includes the plugin and its Windows launcher. The bridge and MCP implementation are adapted from [whatsapp-mcp-go at af005a9](https://github.com/iamatulsingh/whatsapp-mcp-go/tree/af005a926c98989461520b6d492e5bb89a87a0ef), which is based on [whatsapp-mcp](https://github.com/lharries/whatsapp-mcp). See [LICENSE](LICENSE) for the upstream MIT notice. Go modules and checksums are recorded in each source module. Dependencies have their own licenses, including [MPL-2.0 for whatsmeow](https://github.com/tulir/whatsmeow/blob/main/LICENSE) and [GPL-3.0 for libsignal](https://github.com/tulir/libsignal/blob/v0.2.2/LICENSE). The source package leaves Go dependencies and built executables out of the archive.

For a GitHub release, tag the source as `v1.1.0` and use the generated source archive or attach the prepared source ZIP. Users extract or clone the source and build locally from the instructions above.
