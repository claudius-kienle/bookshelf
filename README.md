# Bookshelf

An ultra-lightweight, self-hosted EPUB library for sharing books with friends on **PocketBook** and **Tolino**.

- **Tiny footprint:** Single static Go binary + SQLite (`CGO_ENABLED=0`), ~15–30 MB RAM on k3s.
- **Invite-only & passwordless:** First run creates your admin account at `/setup`; afterwards friends join via one-time invite links and sign in with a 6-digit email code or clickable magic link (zero passwords to remember).
- **Everyone can upload & share:** Drag/select `.epub` files; title, author, description, and cover are extracted automatically.
- **Your reading style:** Each user can pick a font, text size, line spacing, margins and alignment in Settings. Bookshelf applies them to a copy of each book on download, OPDS, `/go` and Send to PocketBook; the stored originals never change. Fixed-layout and copy-protected books are delivered as they are.
- **PocketBook:** 1-click **Send to PocketBook** via SMTP (`@pbsync.com`), plus an `/opds` Atom feed (HTTP Basic Auth).
- **Tolino:**
  - **4-character `/go` transfer codes** (like `send.djazz.se`): pick a book on your phone → type the 4-char code on `your-domain/go` in the Tolino browser → instant EPUB download with zero login typing on e-ink.
  - **E-Ink UI mode:** Auto-enabled on Tolino/PocketBook user agents (or toggle `?eink=1`) for high-contrast, zero-JS browsing directly on the e-reader.

## Local Development (with Pixi)

```bash
pixi run dev
```

Open `http://localhost:8080` to create your admin account.

```bash
pixi run test
pixi run build
```

## Configuration (Environment Variables)

| Variable | Default | Description |
| --- | --- | --- |
| `PORT` | `8080` | HTTP listen port |
| `DATA_DIR` | `./data` | Directory for `bookshelf.db`, `books/`, and `covers/` |
| `BASE_URL` | `http://localhost:8080` | Public URL used in invite links and `/go` hints |
| `MAX_UPLOAD_MB` | `100` | Max upload request size in MB |
| `ALLOW_MEMBER_INVITES` | `false` | If `true`, non-admin members can also generate invite links |
| `SMTP_HOST` | *(empty)* | SMTP server hostname for Send-to-PocketBook |
| `SMTP_PORT` | `587` | SMTP port (`587` for STARTTLS, `465` for implicit TLS) |
| `SMTP_USER` | *(empty)* | SMTP username |
| `SMTP_PASS` | *(empty)* | SMTP password |
| `SMTP_FROM` | *(empty)* | Sender email address (whitelist this in PocketBook settings) |
| `SMTP_TLS` | `starttls` | `starttls`, `tls`, or `none` |

## Deploying on k3s (Helm)

The Helm chart in `charts/bookshelf` includes a Traefik `IngressRoute` (`websecure`), a `cert-manager` `Certificate`, and a `PersistentVolumeClaim` (`helm.sh/resource-policy: keep`).

1. Create an SMTP secret in your namespace (recommended so credentials stay out of git):
   ```bash
   kubectl create namespace bookshelf
   kubectl create secret generic bookshelf-smtp -n bookshelf \
     --from-literal=SMTP_HOST=smtp.example.com \
     --from-literal=SMTP_PORT=587 \
     --from-literal=SMTP_USER=books@example.com \
     --from-literal=SMTP_PASS=... \
     --from-literal=SMTP_FROM=books@example.com \
     --from-literal=SMTP_TLS=starttls
   ```
2. Create a local (gitignored) `values-prod.yaml` with your domain, cluster issuer, storage class, and `smtp.existingSecret: bookshelf-smtp`.
3. Install/upgrade via Helm:
   ```bash
   helm upgrade --install bookshelf ./charts/bookshelf \
     -n bookshelf --create-namespace \
     -f ./charts/bookshelf/values-prod.yaml
   ```
