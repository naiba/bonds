# CardDAV / CalDAV

Bonds includes a built-in CardDAV and CalDAV server. This allows you to sync contacts and calendars with external applications like Apple Contacts, Thunderbird, GNOME Contacts, and other DAV-compatible clients.

## Endpoints

| Protocol | URL | Description |
|----------|-----|-------------|
| CardDAV | `/dav/` | Contact synchronization |
| CalDAV | `/dav/` | Calendar synchronization (important dates, tasks) |
| Discovery | `/.well-known/carddav` | Auto-discovery redirect |
| Discovery | `/.well-known/caldav` | Auto-discovery redirect |

## Authentication

DAV clients use **HTTP Basic Auth** (not JWT), because most DAV clients do not support token-based authentication.

| Scenario | Credentials |
|----------|-------------|
| 2FA **disabled** | Email + password, or email + Personal Access Token |
| 2FA **enabled** | Email + Personal Access Token **only** (password is blocked) |

### Personal Access Tokens for DAV Sync

Personal Access Tokens are highly recommended for DAV clients even when Two-Factor Authentication is disabled.

- You can generate tokens under **Settings > API Tokens**.
- Provide a clear description and an optional expiration period.
- Copy the token upon generation, as it is only displayed once.
- In your DAV client, enter your **email address** as the username and the generated token (prefixed with `bonds_`) as the password.

::: warning
When you enable 2FA, any DAV clients using your password will stop syncing. Update them to use a Personal Access Token instead.
:::

## What Gets Synced

### CardDAV (Contacts to compatibility vCard 3.0)

The CardDAV server uses UTF-8 vCard 3.0 for broad compatibility with Apple Contacts and other DAV clients. Manual and REST vCard exports remain vCard 4.0.

| Bonds Field | vCard Property |
|-------------|---------------|
| First + Last name | `FN`, `N` |
| Phone numbers | `TEL` |
| Email addresses | `EMAIL` |
| Addresses | `ADR` |
| Selected contact avatar | `PHOTO` |

Uploaded PNG, JPEG, GIF, and WebP avatars are embedded in the vCard, so clients do not need a separate authenticated download. Only the selected avatar is included; other gallery photos and generated initials are omitted. Local images up to 10 MiB are embedded. Missing files, unsupported content types, and files larger than 10 MiB are omitted without blocking contact synchronization; the selected avatar and stored file are unchanged. Existing remote photo URLs remain URI properties and are not fetched by the server.

Upload, select, or remove avatars in Bonds. CardDAV photo writes are not imported; editing other contact fields from a DAV client preserves the selected avatar. Changes to the returned photo also change the contact ETag.

On Linux, confined photo reads use `openat2` (Linux 5.6+) and do not require permission to list the upload directory. If that syscall is unavailable or blocked, or on other operating systems, the standard-library fallback requires a readable upload directory. In all cases, local photo paths and symlinks must stay within the upload directory.

### CalDAV

| Bonds Entity | iCal Type | Notes |
|-------------|-----------|-------|
| Important dates | `VEVENT` | With `RRULE=YEARLY` for recurring dates |
| Tasks | `VTODO` | Task due dates and status |

## Choosing What Your Devices Sync

Each vault member chooses, for themselves, which contacts and fields of a vault their own CardDAV devices receive. Open **Settings → CardDAV sync on my devices**. Every member can do this, including Viewers. The choice never changes Bonds data or what other members' devices receive.

- **Conditions** decide which non-archived contacts appear. A condition is either *field is filled* (phone, email, first name, last name, nickname, company, job title or postal address with a non-blank value) or *has label* (one of the vault's labels). Combine them with **All conditions** or **Any condition**. Without conditions, the whole vault is synchronized.
- **Synchronized fields** decide which vCard fields are sent: nickname, company and job title, birthday, anniversary, phone numbers, email addresses, postal addresses, social profiles, notes and photo. Names and identifiers are always sent. Without a selection, every field is sent.

Contacts that stop matching disappear from your devices at the next sync but stay in Bonds. Bonds asks for confirmation before you add a label condition. Use the checkboxes in the contact list to label many contacts at once.

Edits from a device only change the fields that device receives. Hidden fields keep their stored values. A contact created on a device receives the labels used in your conditions (all of them under *All conditions*, the first one under *Any condition*) so it stays visible. If one of these labels has been deleted, the device's create request is rejected with `409 Conflict`. A label condition whose label was deleted matches no contact. External DAV subscriptions, CalDAV and vCard exports are not affected by these settings.

When upgrading from a version with the vault-level CardDAV filter in Vault Settings, that filter is copied into the configuration of every member of the vault at that time, so their devices keep receiving the same contacts. Members who join later start with the whole vault.

## DAV Sync Subscriptions

In addition to exposing Bonds as a DAV server, each vault can subscribe to external CardDAV address books from the vault's **DAV Sync** page.

- **Create a subscription** with the remote server URI, username, password, optional address book path, sync direction, and frequency.
- **Test Connection** checks the remote server and discovers available address books before saving. If one address book is found, Bonds selects it automatically.
- **Sync directions**: Pull Only imports remote contacts into the vault, Push Only sends local contact changes to the remote address book, and Bidirectional does both.
- **Schedule and manual runs**: the default frequency is 180 minutes, with options from 30 minutes to 24 hours. Use **Sync Now** to trigger an immediate run.
- **Sync logs** record created, updated, deleted, pushed, skipped, and error events for each subscription.
- Remote passwords are encrypted at rest using a key derived from `JWT_SECRET`.

## Client Setup

### Apple Contacts / Calendar (macOS / iOS)

1. Go to **Settings > Accounts > Add Account > Other**.
2. Choose **Add CardDAV Account** or **Add CalDAV Account**.
3. Enter:
   - Server: `https://your-bonds-domain.com`
   - Username: your email
   - Password: your password (if 2FA is enabled, use a Personal Access Token)

The well-known URLs (`/.well-known/carddav`, `/.well-known/caldav`) enable automatic discovery.

### Thunderbird

1. Open **Address Book > New > CardDAV Address Book**.
2. Enter the URL: `https://your-bonds-domain.com/dav/`
3. Authenticate with your Bonds credentials.

## ETags

CardDAV address objects use an ETag derived from the complete serialized vCard, so changes to phone numbers, email addresses, and other related data trigger synchronization. Other DAV resources continue to use their `UpdatedAt` timestamp. Clients use these ETags to detect changes and sync efficiently.
