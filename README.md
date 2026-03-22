Note: this is a vibe-coded project, run at your own risk.

# Google Contacts name normalizer

A small **Go CLI** that connects to your Google account with OAuth2, lists contacts via the [Google People API](https://developers.google.com/people), and—only with your confirmation—**renames** contacts so the **entire display name** is **lowercase** and stored in a **single field**: `givenName` (first name). Structured fields such as family name, middle name, honorifics, phonetic names, and conflicting unstructured name text are cleared. **No other fields** (email, phone, notes, etc.) are modified.

This is useful if you want a consistent “full name in first name only, all lowercase” layout across Google Contacts.

---

## What you need

- **[Go](https://go.dev/dl/)** — this module uses **Go 1.26.1** (see `go.mod`). Use that version or newer compatible toolchain.
- A **Google Cloud project** where you enable **People API** and create **OAuth 2.0 credentials** (steps below).

---

## Google Cloud setup (one time)

Do this in [Google Cloud Console](https://console.cloud.google.com/) for the project you will use.

### 1. Enable the API

**APIs & Services → Library** → search **“Google People API”** → **Enable**.

### 2. OAuth consent screen

**APIs & Services → OAuth consent screen**

- Choose user type (**External** for a personal Google account, or **Internal** if your Workspace restricts it).
- Add the scope **`https://www.googleapis.com/auth/contacts`** (shown as something like **“See, edit, download, and permanently delete your contacts”** in the picker).
- While the app is in **Testing**, add every Google account that will run this tool under **Test users**.

### 3. OAuth 2.0 Client ID — use **Web application** (not Desktop)

**APIs & Services → Credentials → Create Credentials → OAuth client ID**

- **Application type: Web application**  
  This project’s flow opens a **browser**, then listens on **localhost** for the redirect. In practice, a **Web application** client with a **loopback redirect URI** has worked reliably; **Desktop**-type clients can be problematic depending on Google’s redirect rules—**use Web application** and the redirect URI below.

- Under **Authorized redirect URIs**, add **exactly** the URL your client JSON will use for the loopback callback, for example:
  - `http://127.0.0.1:8085/`
  - or `http://localhost:8085/`  

  The downloaded `credentials.json` must list the **same** `redirect_uris` entry that you configure here (the Go code uses the **first** redirect URI from that file when starting the local server).

- **Download JSON** from Google and save it as **`credentials.json`** in this project directory (or pass `-credentials` to point elsewhere).  
  The repo includes **`credentials.example.json`** with placeholders only—copy it to `credentials.json` and replace values if you prefer to assemble the file by hand; do **not** commit real secrets.

### 4. Billing (optional)

Enabling billing is **not** required for basic OAuth and API use, but **raising People API quotas** in Cloud Console may require a billing account if Google asks for it.

---

## Install and run

From the project directory:

```bash
go mod download
go run .
```

Or build a binary:

```bash
go build -o google-contacts .
./google-contacts
```

### First run: sign in

If **`token.json`** does not exist, the program prints an **authorization URL**. Open it in a browser, sign in with the Google account whose contacts you want to change, and approve access. Google redirects to your **localhost** URL; the tool receives the code, exchanges it for tokens, saves **`token.json`**, and continues.

- Delete **`token.json`** to force sign-in again next time.
- Keep **`credentials.json`** and **`token.json`** private; do not commit them to git.

---

## Command-line flags

| Flag | Default | Meaning |
|------|---------|---------|
| `-credentials` | `credentials.json` | Path to the OAuth **client** JSON from Google Cloud |
| `-token` | `token.json` | Path to store the OAuth **access/refresh** token |
| `-dry-run` | off | Plan only: print what would change; **no** writes to Google |

Examples:

```bash
# Preview all planned renames (no API updates)
go run . -dry-run

go run . -credentials /path/to/client_secret.json -token /path/to/token.json
```

---

## Behavior in detail

### Who gets processed

The tool only considers contacts that have an **updatable** source (`CONTACT`, `DOMAIN_CONTACT`, or `OTHER_CONTACT` in metadata). It **derives** a full name from the contact-backed name when possible (display name → unstructured → given/middle/family parts), lowercases and trims it to a **target** string, then updates if that target is non-empty and the contact **does not already** match the rule: **full string in `givenName` only**, **all lowercase**, with other name subfields empty or non-conflicting.

Contacts that already match are skipped **silently** in interactive mode. In `--dry-run`, they appear as `[ok]`.

### Dry run (`-dry-run`)

- Prints **`Contacts to process: N`** (count of contacts that still need normalization).
- For each such contact, prints **`[plan]`** with **from** / **to** (givenName-only target).
- For contacts already compliant, prints **`[ok]`**.
- For contacts with no usable derived name, prints **`[skip]`**.

**No** prompts and **no** updates.

### Interactive mode (default)

1. Prints **`Contacts to process: N`** at the start.
2. For each contact that needs a change, shows current fields and the proposed **`givenName`**, then prompts:

| Input | Action |
|--------|--------|
| **y** / **yes** | Apply this contact |
| **s** / **skip** / empty | Skip this contact |
| **q** / **quit** | Exit the program |
| **a** / **all** | Apply this one and **auto-apply** all remaining (no further prompts for this run) |

3. After each **successful** update **and** verification, prints **Updated and verified** and **`Remaining to process: R`** (how many pending items are still **after** this one in the queue).

### How writes work (implementation summary)

- **List** connections with pagination (`people.connections.list`).
- **GET** each contact with **CONTACT** / **DOMAIN_CONTACT** read sources only (not `OTHER_CONTACT` on `people/*` GET—Google returns 400 if you request that read source there).
- **Update** via **`batchUpdateContacts`** with `updateMask=names`, replacing the contact name with **`givenName` = target** and clearing other parts; if a surname still appears in the response, **one retry** uses explicit JSON **null** clears on subfields.
- **Verify** by GET again and checking the CONTACT-backed name row.

### Rate limiting (HTTP 429)

The People API enforces quotas on **critical read** operations (roughly on the order of **90 reads per minute per user per project** by default). If Google returns **429**, the tool **logs**, **waits 1 minute**, and **retries** the same operation until it succeeds or a non-429 error occurs. For large batches, expect pauses or request a **quota increase** in Cloud Console (**IAM & Admin → Quotas**, filter **People API** / critical read metrics).

---

## Security

- **`credentials.json`** — OAuth client id and **client secret**; anyone with it can impersonate your app’s OAuth client.
- **`token.json`** — access and **refresh** tokens; anyone with it can use your Contacts access until you revoke it.
- **`.gitignore`** already lists these files; **never** commit them or paste their contents into issues, chat, or screenshots.
- If either file was **ever leaked or committed**, go to [Google Cloud Console](https://console.cloud.google.com/) → **Credentials** → rotate or recreate the OAuth client **secret**, and remove old **refresh tokens** under your Google Account → **Security** → third-party access (or sign out / revoke the app’s access) so old `token.json` values stop working.

---

## What this tool does **not** do

- Does not change email, phone, addresses, labels, photos, or other non-name fields.
- Does not use PROFILE-only name rows for edits; it updates **contact-backed** name data.
- Does not bulk-run without per-contact confirmation unless you choose **a** (apply all remaining).

---

## Troubleshooting

| Issue | What to try |
|--------|-------------|
| **Redirect URI mismatch** | The URI in **`credentials.json`** (`redirect_uris`) must **exactly** match an **Authorized redirect URI** on the **Web application** OAuth client (scheme, host, port, path, trailing slash). |
| **Wrong OAuth client type** | Create a **Web application** client with a loopback URI; avoid relying on **Desktop** if you hit redirect or Google Console issues. |
| **Access blocked / app not verified** | In **Testing**, only **test users** you listed can authorize. |
| **429 / Quota exceeded** | Wait for automatic retry, slow down, or request higher **People API** quotas in Google Cloud. |
| **Verification WARNING after update** | The API may not have persisted the shape you expect; refresh Google Contacts in the browser. The tool already retries with null clears when surname remains. |
| **400 “Cannot request source READ_SOURCE_TYPE_OTHER_CONTACT”** | This codebase intentionally does not request that read source on standard `people/{id}` GET / batch update reads. |

---

## License / project

Single-package Go program: **`main.go`**. Dependencies are pinned in **`go.mod`**. Official libraries: **`google.golang.org/api/people`**, **`golang.org/x/oauth2`**, **`google.golang.org/api/googleapi`**.
