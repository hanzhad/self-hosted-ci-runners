# GitHub Apps Guide

Use GitHub Apps as the primary authentication method for `self-hosted-ci-runners`.
GitHub Apps replace long-lived Personal Access Tokens (PATs) with short-lived installation tokens (1 hour TTL) and per-host RSA private keys (`PEM`).

## 1. Recommended Topologies (Decision Matrix)

Choose the topology that matches your trust boundaries and team size.
An agent asked to "configure GitHub Apps" should start with this table and confirm which scenario applies.

| Scenario | Recommended Topology | Pros | Cons |
| :--- | :--- | :--- | :--- |
| **Solo developer (trusted hosts only)** | **1 Private App** (`Only on this account`) + **1 unique `PEM` key per host** | Single repository list; rotate or revoke one host without affecting others; zero cross-account exposure. | Cannot install on another user's account or a different organization. |
| **Solo developer + untrusted or temporary VPS** | **2 Apps split by trust boundary**: `ci-runners-trusted` (personal hosts) and `ci-runners-vps` (temporary VPS) | Compromising or returning the VPS never exposes personal or unrelated repositories. | Two App configurations to keep in sync. |
| **Team with personal repos + shared projects + 24/7 server** | **1 Public App per person** (personal hosts) + **1 Organization-owned Public App** (shared servers & team repos) | Personal repositories stay isolated; `Organization Owners` and `App Managers` co-administer the shared App and revoke `PEM` keys; developers offload a 24/7 shared server when online. | Slightly more initial setup (creating one free GitHub Organization for the shared App). |

### Separate Apps by Tool Role

Never reuse a CI runner GitHub App for code or pull-request automation tools.
Keep two distinct Apps so a runner host never holds write access to source code:

- **CI runner App:** `Administration: Read and write`, `Actions: Read-only` (no `Contents: write` or `Pull requests: write`).
- **Code/PR orchestrator App:** `Contents: Read and write`, `Pull requests: Read and write` (no `Administration`).

### Multi-Admin Ownership

GitHub Apps owned by a personal account have only **one** administrator (the account owner).
To let multiple teammates generate and revoke `PEM` keys for a shared server:

1. Create a free GitHub Organization (it does not need to host repositories).
2. Create the shared GitHub App inside that Organization.
3. Grant teammates the **Organization Owner** role or assign the **App Manager** role to specific members or teams.

To move an existing personal App into an Organization, open `App Settings -> Advanced -> Transfer ownership`.

## 2. Public Apps, Double Opt-In, and the `PEM` Scope Rule

### Double Opt-In Model

Private repositories work with **Private Apps** (`Only on this account`) on any GitHub plan.
Switch an App to **Public** (`Any account`) only when you install it across multiple accounts or organizations.

Public visibility alone never grants compute or repository access. Both sides must opt in:

1. **Repository owner opt-in:** The owner installs the Public App on specific repositories (`Only select repositories`).
2. **Runner host opt-in:** The host operator adds `<owner>/<repo>` to `repos:` in `config.yaml`.

If an unknown user installs your Public App on their repository, your runner ignores it unless `<owner>/<repo>` is listed in your `config.yaml`.

### Critical `PEM` Scope Rule

> [!WARNING]
> You cannot restrict an individual `PEM` private key to a subset of repositories.
> Every `PEM` key signs JWTs for the entire GitHub App and accesses every repository where that App is installed.

- **Never** copy a personal App `PEM` key onto a shared server or teammate-accessible machine.
- Use a separate App scoped only to the shared repositories for any multi-user host.

## 3. Required Permissions and App Creation

### Permissions

Configure these exact permissions (matches `internal/forge/github/manifest.go`):

- **Repository permissions:**
  - `Actions`: `Read-only`
  - `Administration`: `Read and write`
  - `Metadata`: `Read-only` (enabled automatically by GitHub)
- **Organization permissions** (only for Organization-installed Apps):
  - `Self-hosted runners`: `Read and write`
- **Webhook:** Uncheck **Active** (`false`).

### Option A: 1-Click Manifest Flow (Recommended)

Run the interactive setup wizard to create the App with exact permissions and zero manual clicking:

```sh
ci-runners auth setup --provider github --method app
```

### Option B: Manual Creation in GitHub UI

1. Open `https://github.com/settings/apps/new` (personal) or `https://github.com/organizations/<org>/settings/apps/new` (organization).
2. Set **GitHub App name** and **Homepage URL**.
3. Uncheck **Webhook -> Active**.
4. Apply the permissions listed above.
5. Under **Where can this GitHub App be installed?**, choose **Only on this account** (Private) or **Any account** (Public).
6. Click **Create GitHub App** and record the **App ID**.
7. Open **Private keys** and click **Generate a private key** (or **New key**) once per host.

## 4. Configuration and `pin-vault` Integration

### `config.yaml`

Add the `forge.github` block to `~/.config/ci-runners/config.yaml` on each host:

```yaml
forge:
  github:
    app_id: 123456
    auth_mode: auto
```

- **`auth_mode: auto`** (recommended during migration): uses the GitHub App token for every repository where the App is installed, and falls back to unlocked PATs for any remaining repositories.
- **`auth_mode: app`** (recommended after migration): disables PAT fallback completely.
- **Optional `installations:` map:** you can pin `<owner>: <installation_id>` under `forge.github.installations` if you want to skip installation lookup.

> [!IMPORTANT]
> `forge.github` fields (`app_id`, `auth_mode`, `installations`) are **startup-bound**.
> Unlike live-reloaded fields (`repos`, `slots`, `egress_mode`, `host_tag`), `orchestrator` constructs its token provider once at startup and ignores `forge.github` edits during hot-reload.
> After adding or changing `forge.github`, wait for `pods=0`, restart the `ci-runners` orchestrator container, and re-run `pin-vault unlock` (or `ci-runners unlock --app --app-id <APP_ID> --stdin`).

### Store One `PEM` Key per Host in `pin-vault`

> [!IMPORTANT]
> GitHub shows a generated `.pem` file **only once** and does not allow renaming keys in the UI.
> Always record the `SHA-256` fingerprint next to the host name in your password manager or `pin-vault` description.

1. Store each host's `.pem` file separately using `--kind github-app-key`:

   ```sh
   pin-vault add ci-runners-app-<label>-<host> --stdin \
     --kind github-app-key \
     --tag ci-runners --tag <host> \
     --description "GitHub App <APP_ID> PEM for <host> (SHA256:<fingerprint>)" \
     --receiver-target <host> \
     -- <receiver-cmd> ci-runners unlock --app --app-id <APP_ID> --stdin
   ```

   For direct local Docker unlock:

   ```sh
   cat /path/to/host-key.pem | docker exec -i ci-runners ci-runners unlock --app --app-id <APP_ID> --stdin
   ```

2. Verify metadata without entering your PIN:

   ```sh
   pin-vault list --detailed --tag ci-runners
   ```

3. Delete the plaintext `.pem` files from your local `Downloads` directory immediately after verifying they are stored in `pin-vault`.

## 5. Key Lifecycle, Host Replacement, and Reload Behavior

### Decommission or Replace a Host

1. Verify `pods=0` with `ci-runners status`.
2. Stop the runner stack on the old host and delete its `PEM` key file.
3. Open **App Settings -> Key pairs / Private keys** and delete **only** the old host's key using its recorded `SHA-256` fingerprint.
   Existing installation tokens expire within 1 hour and cannot renew without the private key.
4. For a replacement host (for example, a new VPS):
   - Generate a new `PEM` key in the same GitHub App.
   - Record its new `SHA-256` fingerprint and host name.
   - Store it in `pin-vault` and unlock the new host.
   - Set a unique `host_tag` in `config.yaml` so runner names never collide.

You do not need to change `app_id`, repository installations, or CI workflows when replacing a host.

> [!CAUTION]
> If a host is compromised and you cannot wait up to 1 hour for cached installation tokens to expire, click **Suspend** on the App installation immediately (or delete the App if isolated).

### What Keeps Keys vs What Clears Keys

- **Keeps RAM keys (`locked=false`):** updating live-reloaded `config.yaml` fields (`repos`, `slots`, `egress_mode`, `host_tag`) and updating worker images (`ci-runner`).
- **Clears RAM keys (`locked=true`):** changing startup-bound fields (`forge.github`, `runtime_profile`, `control_addr`, `paths`), recreating or restarting the `ci-runners` orchestrator container, or rebooting the host. The default `docker-compose.yml` mounts a container-scoped `tmpfs` at `/run/ci-runners`, so `/run/ci-runners/pat.d` and `/run/ci-runners/secrets.d` reset on container restart/recreation. Re-run `pin-vault unlock` afterward.

## 6. Post-Migration Cleanup Checklist

After every repository in `repos:` is covered by your GitHub App installation:

1. Switch `auth_mode: auto` to `auth_mode: app` in `config.yaml` on every host.
2. Wait for `pods=0`, restart the `ci-runners` orchestrator container, and re-run `pin-vault unlock` (required because `forge.github.auth_mode` is startup-bound).
3. Confirm `ci-runners status` reports `locked=false` and `paused=false`, and verify a test job runs cleanly on each host before revoking legacy PATs.
4. Revoke every legacy fine-grained or classic PAT in GitHub (`Settings -> Developer settings -> Personal access tokens`).
5. Remove legacy PAT entries from `pin-vault`:

   ```sh
   pin-vault remove <legacy-pat-entry-name>
   ```

6. Confirm no leftover `*.private-key*.pem` files remain in your local `Downloads` directory.
