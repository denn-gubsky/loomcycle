# Sync with a Google Doc

[Documents](../DOCUMENTS.md)

A document source of kind `google_docs` (operator yaml `document_sources`, or a `DocumentSourceDef`) is a Google Doc reached through a mounted Google Docs MCP server: `config.mcp_server` names the server, and nothing else is set (the server carries its own `$oauth:` or `$cred:` credential). `set_remote` binds one document to one existing doc (`remote_ref` the doc's id or its `https://docs.google.com/document/d/<id>/...` URL); a google_docs source binds no folder, and a doc with several tabs is refused.

- **By section, against a base.** As for Skybits: each heading of the doc is a part, a level below the document's title, keyed by heading path and matched against the binding's base. `pull`, `push` and `both`, the conflict rules and records, `resolve_conflict`, the mass-change guard, `diff_remote` and change-driven push behave as for a git binding.
- **Compared in canonical Markdown.** The doc is read as Markdown and a part's Markdown is written as Docs requests. Both sides are compared in the form a text has after one trip to the doc and back, so a sync never loops on a spelling the doc does not keep.
- **An embed is never expanded.** A `![[target]]` line written here goes to the Google Doc as that text, and stays an embed here when someone edits the same part there. An embed line typed there comes in as plain text. So does one moved there to another part, or repeated: a part gets back only the embeds it holds here. Text that only shows the syntax, such as `!\[\[target\]\]`, stays text; if a part holds the same target both as an embed and as such text, and one of them is removed or added there, all of them come in as text. An embed in a link's URL there comes in with its square brackets escaped (`%5B`, `%5D`), so it is not an embed here. The exception is the text of code: an embed line typed there inside code comes in as written, and is an embed here. Several spellings are embeds here but not to a sync: one after a backslash (`\![[target]]`), one with a line break inside its brackets, and one in a link's URL, in a link's title, in the language of a code block or in raw HTML. When someone edits such a part there, that embed is not kept: the first two become plain text, the one in a URL gets its brackets escaped, and the title, the language or the HTML tag is dropped. A part where many embeds cannot come back (for example, targets with a `|` in a table) may get the others back as plain text too. See [Sync with a git repository](sync-git.md).
- **One change after an upgrade.** Releases up to v1.195.0 misread text that shows an HTML entity, such as `&amp;` in a Google Doc, and square brackets, a backslash or an HTML entity in a link's URL. Now they read right, so such a part looks changed there once. A `pull` or `both` replaces the part here with the corrected text, without a conflict; the document's history keeps the old text. A `push` binding stops as `remote_ahead` until someone runs the sync once with `direction: pull`. If the part was also changed here, it is a conflict.
- **What crosses.** Headings, paragraphs, bulleted and numbered lists (nested), quotes (an indented paragraph), code (Roboto Mono; a code block at 9pt), bold, italic, strikethrough and http(s) or mailto links. A table in the doc is read as a Markdown table. The doc's title is read and comes here; it is never written there (neither tool can). A title changed here stays here and is not taken for a rename there. The text before the doc's first heading crosses both ways as the document's opening text.
- **A suggestion is not text.** A suggested insertion is not read, so a suggestion alone is no change. A section holding a pending suggestion is not written over.
- **A push writes section by section.** Only sections whose text differs are written, each body replaced inside its own paragraphs (a heading keeps its style and its `headingId`), all in one `update_doc` batch under `writeControl.requiredRevisionId`, the revision read. A doc anyone changed since the read refuses the whole batch and nothing is written; a sync in both directions starts again from a fresh read (at most three times), a push stops at `remote_ahead`. A part new here is inserted before the section it precedes, at its siblings' level. A sync never removes or moves a section there, and never creates or removes a doc (Q6).
- **What a push refuses.** A part holding what a Google Doc would lose (a table, an image, raw HTML, a horizontal rule, a relative link, a list nesting bulleted and numbered items), and a section of the doc holding a table, an embedded object or a pending suggestion, refuse the whole write, naming each part. Nothing is written there and the binding records `last_outcome: failed`. A partial or lossy write never happens.
- **No change cursor.** Neither tool lists the doc's history, so every sync reads the doc whole. `remote_revision` is the doc's `revisionId`.
- **A doc gone** (or no longer readable: Google answers both "not found") leaves the binding `remote_gone`; the document's source is not marked removed.
- **Who it acts as.** As for Skybits: every call acts as the binding's subject, on a server the subject's tenant or the operator mounted. Only `read_doc` and `update_doc` are called; any other tool the server offers (a Drive tool) is refused before the server is reached. Each call is asked of the subject's access-control rules as `invoke` on `mcp:<server>/<tool>` and writes a `document_sync_mcp` audit line. A credential the subject does not hold leaves the binding `needs_reauth`.

**Setting up Google's server.** Google hosts the Docs MCP server at `https://docsmcp.googleapis.com/mcp/v1`. A sync reaches it with an `$oauth:` credential that refreshes itself (RFC IM), so the binding keeps working for weeks without anyone touching it. The deployment needs `LOOMCYCLE_PUBLIC_URL` (the sign-in returns to it) and `LOOMCYCLE_SECRET_KEY` (the credential is sealed with it).

1. **A Google Cloud project.** Pick or create one and enable both APIs: `gcloud services enable docs.googleapis.com docsmcp.googleapis.com --project <project>`.
2. **The consent screen.** In *Google Auth Platform* (APIs & Services → OAuth consent screen), set the audience to **External** and **publish the app In production**. An app left in *Testing* gets refresh tokens that expire after 7 days, and the sync then stops. An app in production that Google has not verified shows each person a one-time "unverified app" warning (*Advanced*, then continue) and may serve up to 100 users; no verification is needed for that.
3. **An OAuth client.** Create a client of type **Web application**. Under *Authorized redirect URIs* add `<LOOMCYCLE_PUBLIC_URL>/v1/_oauth/credential/callback`, exactly as loomcycle shows it (the credential's `oauth.redirect_uri`, step 4). Keep the client id and the client secret for the next step. (A device-flow client cannot be used: Google keeps that flow to *TVs and Limited Input devices* clients, which may not ask for the `documents` scope.)
4. **The credential.** Create an OAuth credential with the static client (here at tenant scope; `user` scope for one person's own Google account):

   ```jsonc
   credentialdef  op=create  scope=tenant  name=gdocs  usage=oauth
     oauth={"resource": "https://docsmcp.googleapis.com/mcp/v1",
            "issuer": "https://accounts.google.com",
            "client": {"registration": "static",
                       "client_id": "<client-id>.apps.googleusercontent.com",
                       "client_secret": "<client-secret>"},
            "scopes": ["https://www.googleapis.com/auth/documents"],
            "authorize_params": {"access_type": "offline", "prompt": "consent"}}
     allowed_urls=["https://docsmcp.googleapis.com/mcp/v1"]
   ```

   The client secret is sealed and never shown again. `access_type: offline` with `prompt: consent` is what makes Google return a refresh token; without it the credential lasts one hour. The `documents` scope reaches only docs the Google account can open, and is enough for sync (it is a sensitive scope, not a restricted one like `drive`).
5. **Connect it.** `credentialdef op=oauth_connect_start scope=tenant name=gdocs` answers an `authorization_url`. Open it in a browser **signed in to the loomcycle Web UI as the same person** who called `oauth_connect_start`, sign in to Google and approve, then confirm on the loomcycle page Google sends you back to. `oauth_connect_status` then reports `connected`. The link works once, for 10 minutes. (The credential's details, the confirmation step and its refusals: [CREDENTIALS.md](../CREDENTIALS.md#a-client-you-registered-yourself--registration-static-and-the-code-flow-rfc-im).)
6. **Mount the server** as an MCPServerDef (or an `mcp_servers` entry), with both headers:

   ```json
   {"transport": "streamable-http",
    "url": "https://docsmcp.googleapis.com/mcp/v1",
    "headers": {"Authorization": "Bearer $oauth:gdocs",
                "X-Goog-User-Project": "<project>"}}
   ```

   `X-Goog-User-Project` names the project of step 1. Without it, Google answers every call with HTTP 403, even with a valid token, and a sync fails.
7. **The source.** A `document_sources` entry (or a `DocumentSourceDef`) of `kind: google_docs` with `config.mcp_server` naming the server, then `set_remote` and `sync` as above.

**In the Web UI** the credentials pages do steps 4 and 5 too: the create form takes the static client's fields, a static credential shows the redirect URI to copy into step 3, and **Connect account** opens Google's sign-in in a new tab.

**For a quick one-hour test** a plain access token works instead of steps 2 to 5: `gcloud auth login --enable-gdrive-access`, then `gcloud auth print-access-token`, stored as a tenant credential (the bare token, with no `Bearer ` prefix, `allowed_urls: ["https://docsmcp.googleapis.com/mcp/v1"]`) and named in the header as `Bearer $cred:<name>`. It stops working when the token expires, an hour later.

Since RFC IC P5 (`/loomcycle/rfcs/document-sync-external`, section 14); the `$oauth:` setup since RFC IM (`/loomcycle/rfcs/rfc-im-oauth-static-client`).
