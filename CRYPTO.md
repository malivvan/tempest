# CRYPTO.md

This document is the reference for everything cryptographic in tempest:
primitives, key hierarchy, key derivation, on-disk cryptographic formats,
signing, authentication, rotation and the threat model. It describes the
current build only; tempest is pre-release and every on-disk format has a single
version.

The implementation lives in `internal/crypto` (primitives and helpers),
`store/system` (identity, accounts, grants, schemas and derivation) and
`store/ledger` (signed append-only log). The stores consume the derived keys
through their `Config` values; they never derive keys themselves.

## Contents

1. [Primitives](#primitives)
2. [Key hierarchy](#key-hierarchy)
3. [Password KDF](#password-kdf)
4. [Key derivation](#key-derivation)
5. [Accounts and authentication](#accounts-and-authentication)
6. [Grants and authorization](#grants-and-authorization)
7. [Value encryption](#value-encryption)
8. [Deterministic AES-SIV](#deterministic-aes-siv)
9. [Store-specific encryption](#store-specific-encryption)
10. [Markers and canaries](#markers-and-canaries)
11. [Field-level policies](#field-level-policies)
12. [Ledger signing](#ledger-signing)
13. [Rotation](#rotation)
14. [Backups, restore and export](#backups-restore-and-export)
15. [Compression and deduplication](#compression-and-deduplication)
16. [Key material lifecycle](#key-material-lifecycle)
17. [Threat model](#threat-model)
18. [Primitive inventory](#primitive-inventory)

---

## Primitives

| Purpose | Primitive | Parameters | Where |
|---------|-----------|------------|-------|
| Password stretching | Argon2id (RFC 9106) | 32-byte output; costs below | `internal/crypto` (`IDKey`), `store/system` |
| Symmetric key derivation | SLIP-0021 | 32-byte keys, `/v1` labels | `internal/crypto/slip21` |
| Ed25519 key derivation | SLIP-0010 | hardened paths | `internal/crypto/slip10`, `store/ledger.DeriveKey` |
| Value encryption | XChaCha20-Poly1305 | 32-byte key, 24-byte nonce, 16-byte tag | `internal/crypto.AEADEngine` |
| Deterministic names/keys | AES-SIV (RFC 5297) | 64-byte key (two AES-256 halves), 16-byte tag | `internal/crypto.SIVEngine` |
| SIV key derivation | HKDF-SHA256 | 64-byte output | `internal/crypto.DeriveSIV` |
| Signing | Ed25519 | 32-byte public key, 64-byte private key, 64-byte signature | accounts, grants, ledger |
| Hashing | SHA-256 | 32-byte digest | chain, field key, KeyID, dedup |
| Compression | Zstandard | self-describing `ZCMP` envelope | `internal/compress` |

XChaCha20-Poly1305 comes from `golang.org/x/crypto/chacha20poly1305` (pure Go,
CGO-free). Argon2id, BLAKE2b, SLIP-0010 and SLIP-0021 are vendored in
`internal/crypto` so the module has no external crypto dependency beyond
`x/crypto`.

Errors returned by the primitives are sentinels: `crypto.ErrAuthFailed`,
`crypto.ErrInvalidKey`, `crypto.ErrInvalidConfig`, `crypto.ErrWrongMode` and
`crypto.ErrEncryptedOrdering`. Callers wrap them with `%w`; `errors.Is` keeps
working.

## Key hierarchy

Nothing symmetric is stored in plaintext. There are three layers:

```text
account password
   │  Argon2id(account salt, cost)
   ▼
account seed (32 B)
   ├── SLIP-0021 "tempest/account/kek/v1"  → KEK (32 B)
   └── SLIP-0010  m/0'                     → account Ed25519 identity

master key M (random 32 B, once per database)
   ├── XChaCha20(M, schema seed)            → each schema's wrapped seed
   └── XChaCha20(KEK, M)                    → each account's wrapped master

schema seed (random 32 B, once per schema)
   └── system.DeriveFromSeed
        ├── SLIP-0021 "tempest/<store>/v1"  → per-store AES key
        └── SLIP-0010  m/0' … m/7'          → per-store Ed25519 keys and the
                                              schema attestation key (m/7')
```

- **`M` never appears on disk.** It exists only wrapped inside account records
  and as the wrapping key of schema seeds.
- **A schema seed never appears on disk.** It is stored wrapped with `M` in the
  schema registry.
- **Authentication is key possession.** A correct password derives the KEK and
  opens the account's wrapped master; a wrong password fails the AEAD open with
  `crypto.ErrAuthFailed`.
- **Only the account password is a shared secret.** The salt and Argon2id
  parameters are public (stored in the account's plaintext head); the identity,
  attestation and wrapped keys are public-key or ciphertext.

## Password KDF

Passwords are stretched with **Argon2id** (`crypto.IDKey`) to a 32-byte seed.
The salt is 16 random bytes per account (`system.SaltSize`), stored in the
account head because it is needed before any key exists.

| Set | Time | Memory | Threads | Use |
|-----|------|--------|---------|-----|
| `FastKDF*` | 1 | 64 MiB | 1 | Tests and short-lived development data |
| `DefaultKDF*` | 3 | 64 MiB | 4 | New accounts (RFC 9106 second recommendation) |
| `StrongKDF*` | 4 | 256 MiB | 8 | High-value secrets on capable hardware |

Validation (`system.ValidateKDFParams`) rejects partial settings and caps the
parameters before deriving: `time <= 100`, `memory <= 1 GiB`,
`threads <= 64`, and `memory >= 8*threads`. A tampered account head therefore
cannot make Argon2id allocate unbounded memory.

`tempest.Options.KDFTime`, `KDFMemory` and `KDFThreads` apply only when an
account is created; an existing account always uses its stored costs.

## Key derivation

### Labels and paths

SLIP-0021 labels are fixed `/v1` domains. Changing one changes every key it
derives:

| Store | Label | Per-store key | Ed25519 path |
|-------|-------|---------------|--------------|
| canary | `tempest/canary/v1` | `Keys.Canary` | — |
| record | `tempest/db/v1` | `Keys.Record` | `m/0'` |
| fstree | `tempest/fs/v1` | `Keys.FSTree` | `m/1'` |
| series | `tempest/ts/v1` | `Keys.Series` | `m/2'` |
| vector | `tempest/vec/v1` | `Keys.Vector` | `m/3'` |
| graphs | `tempest/graphs/v1` | `Keys.Graphs` | `m/4'` |
| object | `tempest/object/v1` | `Keys.Object` | `m/5'` |
| search | `tempest/fts/v1` | `Keys.Search` | `m/6'` |
| events | `tempest/events/v1` | `Keys.Events` | — |
| queues | `tempest/queues/v1` | `Keys.Queues` | — |

The schema attestation keypair is derived at `m/7'`
(`system.AttestationPath`). The account identity is derived at `m/0'`
(`system.IdentityPath`). The KEK uses the SLIP-0021 label
`tempest/account/kek/v1`.

`system.DeriveFromSeed(seed)` builds a `Keys` value from a 32-byte seed:
ten SLIP-0021 keys and the seven per-store Ed25519 private keys. It is used for
a schema seed; the same function accepts any 32-byte seed, which is what makes
the derivation testable in isolation. `Derive(password, salt, …)` is the
password → seed → `Keys` convenience path.

### Schema derivation

`system.DeriveSchema(seed, name, path)` calls `DeriveFromSeed` and shapes the
result into the public `Schema` value:

- `Schema.Secret(store)` — the store's symmetric AEAD key (a copy).
- `Schema.SigningKey(store)` / `Schema.PublicKey(store)` — the store's Ed25519
  keypair; nil for events and queues.
- `Schema.Attestation()` / `Schema.AttestationKey()` — the `m/7'` keypair.
- `Schema.SIVInfo(store, domain)` — the domain string for the deterministic
  name cipher.

The per-store Ed25519 keys are schema-scoped attestation keys. The active
append-only ledger signs with the **account identity**, not these keys (see
[Ledger signing](#ledger-signing)).

## Accounts and authentication

### Header

`system/header` is the only record read before any key exists. It is plaintext
and holds no secret:

```text
"TEMP" | version(1) | schemaNameLen(2, BE) | default schema name | admin pub(32)
```

The administrator public key authenticates grant records. A malformed header is
refused with `ErrCorruptHeader`; a database without one is bootstrapped by
`tempest.Open` (`system.Bootstrap`). A second bootstrap is refused with
`ErrAlreadyInitialized`.

### Account record

`system/accounts/<username>`:

```text
headLen(4, BE) | head JSON | body JSON
head = { version, username, salt, kdf_time, kdf_memory, kdf_threads,
         identity, origins, previous_identities }
body = { wrapped_master }
```

- The **head is plaintext** because the salt and KDF costs are needed before the
  KEK exists; the public identity and origin rules are not secret.
- `wrapped_master` is `XChaCha20(KEK, M)` — already ciphertext, so it is stored
  as produced rather than sealed a second time.
- `previous_identities` are the identities the account used before password
  changes. They keep old ledger events verifiable without rewriting history.

`system.NewAccount` generates the salt, derives the KEK and identity, wraps the
master and returns the record. `system.CreateAccount` persists it and refuses a
duplicate username.

### Authentication

`system.Authenticate(bdb, username, password, originLabel)`:

1. Loads the plaintext head.
2. Derives `(KEK, identity)` from the password and the stored salt/costs.
3. Opens `wrapped_master` with the KEK. Failure is `ErrAuthFailed` (which wraps
   `crypto.ErrAuthFailed`).
4. Compares the derived identity with the stored identity in **constant time**
   (`crypto/subtle`).
5. Applies the origin filter. A mismatch is `ErrOriginDenied`.
6. Loads and verifies the grant record.
7. Returns a `Session` holding the unwrapped master, the account identity, its
   private key and the verified grants.

**Anti-enumeration.** An unknown username runs the same Argon2id work with a
fixed dummy salt and a failing AEAD open (`dummyAuthenticate`) and returns the
same `ErrAuthFailed`, so a caller cannot tell "unknown user" from "wrong
password" by result or by the KDF's cost.

**Origin rules.** `OriginRule{Label, Suffix, Deny}` is an opaque caller-supplied
label matched exactly or as a prefix. Deny rules win; if any allow rule exists,
the label must match one. No rules means every origin is allowed. The filter is
evaluated only after the password proves out.

The password is a Go string and cannot be reliably wiped from memory; temporary
`[]byte` copies used for derivation are wiped. `Session.Close` wipes the master.

### Account record and validation

An account record is versioned (`accountRecordVersion = 1`) and validated before
it is written:

- Username: non-empty, at most 128 bytes, no NUL byte and no `/`.
- Salt: at least 16 bytes (`system.SaltSize` is the generated length).
- KDF costs: complete and inside the bounds in [Password KDF](#password-kdf).
- Identity: exactly 32 bytes.
- Wrapped master: present and non-empty.

The body holds only the KEK-wrapped master, which is already ciphertext; it is
not sealed a second time. The head is plaintext, so an attacker with the file
sees the username, salt, KDF costs, public identity and origin rules, plus the
size of the wrapped key — but cannot derive the KEK without the password.

### Bootstrap

The first `tempest.Open` on a database with no header bootstraps it
(`system.Bootstrap`):

1. Generates a random 32-byte master key `M`.
2. Creates the default schema (name `default` unless `BootstrapOptions`
   overrides it), which stores `XChaCha20(M, seed)`.
3. Creates the owner account from the supplied username and password, wrapping
   `M` under the owner's KEK.
4. Writes the header with the default schema name and the owner identity as the
   administrator public key.
5. Signs the owner's grants (`read+write` on the default schema) with the owner
   identity and returns the owner's session.

A second bootstrap is refused with `ErrAlreadyInitialized`. `tempest.Open`
calls bootstrap when the header is absent; `Options.Username` defaults to
`"default"`, and `Options.Origins` configures the owner's origin filter.

### Adding an account

An account is added by creating a record with `system.NewAccount(username,
password, master, kdf, origins)` and persisting it with
`system.CreateAccount(bdb, master, rec)`:

- `NewAccount` generates a fresh salt, derives the new account's KEK and
  Ed25519 identity from the supplied password, and wraps the **same master key**
  `M` under that KEK. The new password is therefore an input to account
  creation; the creator supplies it.
- `CreateAccount` validates the record and refuses a duplicate username with
  `ErrAccountExists`.
- Creating an account requires `M`, so it is an authenticated operation. The
  root package exposes schema administration (`CreateSchema`) to the
  administrator; account creation is a `system` operation performed by a caller
  that already holds the master (typically the administrator).

### Multiple accounts

Every account wraps the same `M` under its own KEK, so any correct
username/password pair opens the database and unwraps the same master key:

- Different credentials, same database: accounts do not have separate data
  keys. Schema seeds are derived from `M` and are the same for every account.
- **Read access is gated by grants, not by per-account key isolation.** An
  account with `M` can derive any schema seed; `Store.Schema` and the accessors
  check the verified grants first, and the ledger verifier requires a write
  grant. This is the documented trade-off of the single-master model: a
  compromised account password exposes `M` and therefore every schema seed,
  even if that account was not granted every schema.
- The per-account KEK prevents one account from opening another account's
  wrapped master without its password; it does not partition the data keys.
- `system.ListAccounts` returns usernames sorted; `system.LoadAccount` returns
  the plaintext head and wrapped body.
- `Session.Close` wipes the session's copy of `M`; the account record keeps only
  the wrapped copy.

### Deleting an account

`system.DeleteAccount(bdb, username)` removes the account record and its grant
record in one transaction. It refuses to delete the last account
(`ErrInvalidAccount`): a database with no credential could never be opened
again. Deleting an account does not shred or re-key any data — it only removes
one way to unwrap `M`.

### Session

`system.Authenticate` and `system.OpenSession` return a `Session`:

- `Master()` — a copy of the unwrapped master key.
- `Identity()` / `IdentityKey()` — the account's Ed25519 public/private key.
- `CanRead(schema)` / `CanWrite(schema)` — answered from the verified grants.
- `Username()`, `Grants()`, `SetGrants(verified)`.
- `Close()` — wipes the master copy.

`OpenSession` performs the same KEK derivation and master unwrap as
`Authenticate` but skips the origin filter; it is used after a password change
to rebuild the running session.

### Administrator and account rotation

The owner account created at bootstrap is the administrator: its identity is
`header.Admin`. Consequences:

- Only a key whose public half equals `header.Admin` can sign grant records
  (`SetGrants` refuses any other signer with `ErrGrantTampered`).
- Only the administrator account can change its password through
  `Store.Rotate`/`system.RotateAccount`. A non-administrator is refused because
  re-signing its grant record needs the administrator key.
- Administrator rotation re-derives the salt, KEK and identity from the new
  password, keeps the same `M`, re-signs **every** grant record with the new
  identity, updates `header.Admin`, and appends the old identity to the
  account's `previous_identities`. It is one transaction; the old password
  stops working and existing ledger events remain verifiable through the
  previous identity.
- Rotation preserves the account's origin rules and KDF costs.

### Losing credentials

- Losing one account password loses that credential only; the database stays
  openable through any other account, and the data is untouched.
- Losing **every** account password makes `M` unrecoverable: there is no
  recovery key and no escrow. Keep the password material backed up separately
  from the database file.
- Deleting the last account is refused for the same reason.
- A backup contains the wrapped masters, so a backup is only as useful as the
  passwords that unwrap it; `BackupFileWithKey` re-keys a copy under a new
  backup password without changing the live account.

### What an attacker learns from account records

The username, salt, KDF costs, public identity and origin rules are readable,
and so are the header's default schema name and administrator public key. The
wrapped master and the sealed grant records are ciphertext. The file therefore
does not reveal the master key or schema seeds, but it does reveal account
names and the existence of schemas. Choose account names and schema names
accordingly.

## Grants and authorization

`system/grants/<username>` is one record per account:

```text
sealed with M: { identity, grants[], signature }
grant = { schema, read, write }
```

- The record is sealed with the master key (`XChaCha20-Poly1305`), so only an
  authenticated account can read grants.
- The `signature` is Ed25519 by the **administrator identity key** from the
  header over a deterministic binary encoding: identity length + identity +
  grant count + each `(schema length + schema + flags byte)`.
- `SetGrants` refuses a signer whose public key is not `header.Admin`.
- `LoadGrants` verifies the signature, validates the grant set, checks that the
  record's identity matches the account's current identity, and returns
  `ErrGrantTampered` otherwise.
- `Session.CanRead`/`CanWrite` consult the verified grants. The ledger verifier
  requires a write grant for the event's schema (see below).

Grants are re-signed by the new administrator identity during an administrator
password rotation; the identity stored in a grant record must stay equal to the
account's identity.

## Value encryption

All encrypted values use **XChaCha20-Poly1305**:

- Key: 32 bytes, derived per store (or per field).
- Nonce: 24 random bytes, generated per write from a buffered `crypto/rand`
  source (`nonceSource`); the buffer only amortises the syscall and does not
  weaken uniqueness.
- Tag: 16 bytes.
- On-disk layout: `nonce || ciphertext || tag`.
- Empty plaintext is still sealed. `Keychain.Open` rejects a zero-length value,
  so truncating a value cannot be read as empty plaintext.
- `Keychain` writes with the primary key and tries each fallback key in order
  when opening. `Config.SecretFallbacks` exposes this for a store that is
  mid-rotation.
- A nil `Keychain` is a plaintext passthrough; the stores use this when
  encryption is disabled for a component.

`tempest.Options.Encrypt` selects components. The **zero value means
`EncryptAll`**; `Plaintext: true` selects none; a partial bit set selects those
components. The selection is per open and is not persisted: each store's marker
fails an open whose mode does not match the stored data.

`Options.Ledger` follows the same zero-value rule (see
[Ledger signing](#ledger-signing)).

## Deterministic AES-SIV

Exact lookups and hidden names need deterministic encryption. tempest uses
**AES-SIV (RFC 5297)** with:

- A 64-byte key (two AES-256 halves) derived as
  `HKDF-SHA256(masterKey, nil, info, 64)`.
- S2V (CMAC) over the plaintext and any associated data, then CTR encryption;
  the ciphertext is `SIV(16) || CTR ciphertext`.
- A constant-time tag comparison; a payload shorter than the 16-byte tag is
  rejected before it reaches the cipher.
- Base64 **RawStdEncoding** for name strings. Its alphabet has no `_`, so an
  encoded name can never contain the `__` separator that composite index keys
  use.

SIV is deterministic, so it leaks equality: the same plaintext under the same
domain and key produces the same ciphertext. It is used only where a value must
be looked up by ciphertext (keys, names, IDs, tokens). Never use it for
free-form data with low entropy unless that leakage is acceptable.

### Domains

The SIV `info` string binds the store, the schema and the sub-domain, so two
schemas can never derive the same name ciphertext:

| Store | Domain (`info`) | Sub-domains |
|-------|-----------------|-------------|
| record | `tempest/record/siv/<schema>/<domain>/v1` | `id`, `index`, `kv` |
| vector | `tempest/vector/siv/<schema>/<domain>/v1` | `id`, `name` |
| series | `tempest/series/siv/<schema>/v1` | — |
| search | `tempest/search/siv/<schema>/v1` | — |

An empty schema name is replaced with `default`.

## Store-specific encryption

Each sub-store decides which of its bytes are sealed; the derived key and the
`Keychain` are shared. The per-store flags map to these behaviours:

### record

- `EncryptRecordKeys` — primary keys, index values and key/value keys are
  AES-SIV ciphertext. Exact lookups work; ordered and prefix lookups return
  `ErrEncryptedOrdering` because ciphertext order is meaningless.
- `EncryptRecordValues` — record values and typed key/value values.
- `EncryptRecordMetadata` — auto-increment counters.
- Bucket names and the codec name remain readable.
- Field policies seal individual string fields under a separate key (below).

### fstree

- `EncryptFSTreeContent` — file content and symlink targets. Without chunking a
  file is one sealed blob; `Config.ChunkSize` splits it into independently
  sealed chunks so a write or truncation rewrites only the affected chunks.
- `EncryptFSTreeMetadata` — inode blobs, hiding names, modes, sizes and times.
- Dedup stores chunks under `chunks/<sha256>` with a per-inode chunk map and
  plaintext reference counts; the `FENC` marker records the dedup bit.
- Content written to an external target is sealed first with the store key in a
  self-describing envelope: `CENC | version(1) | nonce || ciphertext || tag`.

### series

- `EncryptSeriesValues` — point values, block payloads and series metadata.
- `Config.BlockDuration` groups points into blocks that are sealed once;
  strongly recommended for high-volume encrypted series.
- `EncryptSeriesNames` — series bucket and metadata names with AES-SIV, using
  the schema-scoped series domain.

### vector

- `EncryptPoints` — point blobs (vectors, payloads, quantized vectors) and
  collection metadata.
- `EncryptVectorPointIDs` — point IDs and the stored point value (which contains
  the ID) with AES-SIV.
- `EncryptVectorCollectionNames` — collection bucket and metadata names with
  AES-SIV, using the schema-scoped vector domain.

### search

- Values (documents, posting lists and index metadata) are sealed when value
  encryption is enabled; the root follows `EncryptRecordValues`.
- `Config.EncryptTokens` encrypts term keys with AES-SIV. This hides the
  vocabulary but still leaks term equality and result sizes. Prefix and fuzzy
  queries are refused (`ErrPrefixUnavailable`/`ErrFuzzyUnavailable`) because
  they need the plaintext vocabulary.

### graphs

- `EncryptGraphValues` seals the JSON node/edge records and closed versions;
  keys stay readable.
- Property-index creation is refused on an encrypted graph
  (`ErrIndexEncrypted`) because index keys would hold property values in the
  clear.

### object

- `EncryptObjectValues` seals object records (content and metadata).
- Outsourced content is sealed before it reaches a target with the `CENC`
  envelope; a plaintext store writes content verbatim.

### events and queues

- Frames and job records are sealed like any other value; each stream/registry
  carries its own version, mode byte and sealed canary.
- The events store canary is `tempest/events/v1/canary`; the job registry's is
  `tempest/jobs/v1`.

## Markers and canaries

Each encrypted store writes an unencrypted marker that records its mode:

```text
magic(4) | version(1) | cipher(1) | flags(1) | [extra(8, LE)] | sealed canary
```

- `magic`: `DENC` (record), `FENC` (fstree), `TENC` (series), `VENC` (vector).
  Graphs, object, events and queues carry their own canary/version records in
  their roots.
- `version` is 1; `cipher` is 1 for XChaCha20-Poly1305. There is no legacy
  cipher identifier: a marker with another value fails the open with
  `ErrWrongMode`.
- `flags` are store-specific feature bits (for example dedup for fstree);
  `extra` carries the fs chunk size or the series block duration.
- The canary plaintext is `base/0x<flags>/0x<extra>` (2 and 16 hex digits), for
  example `tempest/db/aead/v1/0x01/0x0000000000000000`. Opening decrypts it and
  compares; this proves the configured key opens the store and that the
  persisted mode matches. Flipping a flag or changing the mode invalidates the
  canary.

Compression is self-describing and **does not** bump the marker or any format.

## Field-level policies

`record.Config.Fields` applies a per-field policy at the codec seam:

- **Sealed** — the field's string value is encrypted on its own, even in a
  plaintext store, before the record value is stored.
- **Redacted** — the value is replaced by the policy's redaction value.
- **Non-indexable** — the field is kept out of indexes; querying a sealed or
  non-indexable field returns `ErrFieldNotQueryable`.

The field key is domain-separated from the value key:

```text
fieldKey = SHA-256("tempest/db/field/v1\x00" || store secret)
```

A sealed field is stored as `"\x00tempest:sealed:v1:" + base64(AEAD)`. Only
`string` fields can be sealed or redacted; `Sealed && Indexable` and a sealed
field without a secret are rejected with `ErrInvalidConfig`.

The policy digest is persisted in `__database/field_policy`; reopening with a
different policy set returns `ErrPolicyConflict`. There is no in-place
re-policy. The ledger digest is computed from the policy-applied form
(redacted values as stored, sealed values as a stable marker), so a sealed
plaintext never reaches the ledger.

## Ledger signing

The ledger (`store/ledger`) is a tamper-evident, append-only, hash-linked log.

### Event

```go
type Event struct {
    Seq      uint64
    Account  string
    Identity ed25519.PublicKey
    Schema   string
    Store    string
    Op       string
    Entity   string
    Digest   []byte   // SHA-256 of the written payload, nil for deletes
    At       int64    // UnixNano
    PrevHash []byte
}
```

The event is encoded with the package's deterministic JSON encoder (object keys
sorted at every depth, no insignificant whitespace). **The encoded bytes are the
bytes signed and stored**:

```text
events/<seq> = encode(Event) || Ed25519(identity, encode(Event))
```

The hash chain uses the same bytes:

```text
PrevHash(first) = SHA-256("tempest/ledger/v1/genesis")
PrevHash(n)     = SHA-256(encode(Event(n-1)))
```

The head record stores the event count and the current tip, so an external
anchor can detect tail truncation.

### Recorder

`ledger.NewRecorder(db, identity, account, schema)` signs every event with the
authenticated account identity and stamps the account and schema. `SetNow`
pins the clock for a replicated FSM so every replica signs the same instant.

`Entry` (store, op, entity, digest, at) is the raw material the sub-stores
report after a committed write. The recorder appends the event in its own short
write transaction, after the data commit.

### Verification

`ledger.Verify(db, authorize)` replays the chain:

1. `Seq` must increase by one from the start/anchor.
2. `authorize(identity, schema)` must return true. The root builds this from the
   account registry and the verified grant records, including the identities an
   account used before a password change; a revoked write grant makes the trail
   unverifiable for that identity.
3. `Ed25519.Verify(event.Identity, encoded, signature)` must pass.
4. `PrevHash` must equal the previous encoded event's SHA-256.

It returns the event count and tip. A missing log is `ledger.ErrNoLog`.

The ledger is enabled per open with `Options.Ledger`; the zero value selects
`LedgerAll`, and `NoLedger` disables it. The flags are not persisted.

## Rotation

### Account password rotation

`Store.Rotate(ctx, RotateOptions{CurrentPassword, NewPassword, Verify})`
changes the password of the **administrator account** the store is open as:

1. Takes `txMu` with `TryLock` (`ErrRotateInTransaction` inside a transaction).
2. Proves the current password with the account's KDF and wrapped master.
3. Optionally runs `VerifyAll` on every opened store.
4. In one transaction: writes a new account record (fresh salt, new KEK and
   identity, the **same wrapped master**), updates the header's administrator
   key and re-signs every grant record with the new identity.
5. Appends the old identity to `previous_identities`, so old ledger events stay
   verifiable.
6. Rebuilds the running session.

The master key and every schema seed do not change, so **no data is
re-encrypted** and every schema stays readable. The old password stops opening
the account. A non-administrator cannot be rotated through this API because its
grant record names its identity and re-signing it needs the administrator key.

Rotating the master `M` itself is not offered: every account stores
`XChaCha20(KEK, M)`, and the KEKs exist only while their passwords are supplied,
so re-wrapping `M` for every account needs every account's password.

### Sub-store key rotation

Callers that manage raw keys can rotate a store with the whole-store methods:

| Store | Method |
|-------|--------|
| `record` | `ReEncrypt` / `RotateAll` |
| `fstree` | `RotateAll` |
| `series` | `RotateAll` |
| `vector` | `RotateAll` |
| `search` | `RotateAll` |
| `graphs` | `RotateAll` |
| `object` | `RotateAll` |
| `events` | `RotateAll` |
| `queues` | `RotateAll` |

`RotateAll(newKey)` rewrites values under the new key in one transaction,
adopts it and drops the old one. It requires exclusive access; `VerifyAll`
re-reads every value and reports `crypto.ErrAuthFailed` for one that does not
decrypt.

Partial re-encryption methods (`fstree.ReEncryptFS`, `series.ReEncryptSeries`,
`vector.ReEncryptCollection`, `search.ReEncryptIndex`,
`graphs.ReEncryptGraph`, `object.ReEncryptBucket`) install the new key while
keeping the old keys as `Keychain` fallbacks. They must be followed by
`RotateAll` before close. They cannot run when deterministic names are
encrypted (`series.EncryptSeriesNames`, `vector.EncryptPointIDs`,
`vector.EncryptVectorCollectionNames`, `search.EncryptTokens`), because the
physical names are derived from the key; those paths return `ErrInvalidConfig`.

There is no in-place plaintext ↔ encrypted migration: export and re-import, or
rotate through sub-stores opened with caller-managed keys.

## Backups, restore and export

- `Backup`/`BackupTo`/`BackupFile` copy the on-disk image (ciphertext included)
  under one bbolt read transaction after flushing vector buffers. The backup is
  a normal encrypted store; restoring it keeps the password and flags.
- `VerifyBackup` reopens the copy read-only, authenticates the account, opens
  the default schema and validates each sub-store's marker and version without
  writing.
- `BackupFileWithKey` produces a backup under a different password: it copies
  the image and re-keys the copy through the account-rotation path. The derived
  password is `"tempest-backup-v1:" + hex(backupKey)`; the manifest records
  `KeyID = SHA-256(backupKey)` (hex), never the key. The live password is not
  accepted on the result.
- `Export`/`Import` is the **logical** migration path (including between
  encryption modes). It does not copy raw keys; records are re-encrypted on
  import with the destination's schema keys. The export container is
  `tempest-export` version 1 and carries checksums, not secrets.

## Compression and deduplication

Compression is applied on the **plaintext side of encryption**:

```text
write: marshal → compress → seal
read:  open → decompress → unmarshal
```

A compressed value is a self-describing `ZCMP` envelope: magic `ZCMP`,
version 1, mode `0x01` (zstd), two reserved bytes, an 8-byte original length and
a zstd frame, in a 16-byte header. Values that do not shrink are stored raw.
The read path always auto-detects the envelope, so compression can be toggled
between opens without a format bump. Never compress ciphertext; keys, index
values, deterministic names, counters and markers are never compressed.

Deduplication is opt-in and content-addressed with **SHA-256 of the plaintext**:

- `fstree` stores chunks under `chunks/<sha256>`, an ordered per-inode chunk map
  and plaintext reference counts. It implies chunked content and content
  encryption.
- `object` stores content under `__blobs__/<sha256>` with reference counts.
- Dedup leaks **plaintext equality**: identical content shares one stored value.
  That is why it is opt-in.

## Key material lifecycle

- Derived byte slices are wiped with `system.Keys.Wipe`/`wipe` (zeroing plus
  `runtime.KeepAlive`). The schema derivation wipes the temporary `Keys` after
  copying the secrets it keeps.
- `tempest.Store.Close` wipes the master, closes the session and clears the
  schema/store caches.
- The account password is a Go string and cannot be reliably wiped; temporary
  `[]byte` copies are wiped after KDF use. Keep passwords out of long-lived
  state, logs and crash reports.
- Schema seeds and the master key are held in memory while the store is open;
  they are not memory-locked.
- Nonces come from `crypto/rand` (buffered, not reused). The AEAD tag is 16
  bytes; the SIV tag is 16 bytes.
- Constant-time comparisons are used for the SIV tag and for the derived-vs-
  stored identity check. Ed25519 verification is the standard constant-time
  implementation.
- A sealed empty value is distinguishable from an empty payload at rest.

## Threat model

Encryption protects **data at rest** against someone who obtains the database
file without a password or key.

It does **not** protect against:

- a compromised running process, memory disclosure or debugger access to keys;
- an attacker who can call the application's API with valid credentials;
- traffic analysis of metadata that is intentionally readable;
- rollback or deletion of whole pages (values are authenticated; bbolt's page
  structure is not a globally authenticated log);
- weak passwords — use high entropy and consider `StrongKDF*` for high-value
  data;
- deduplication under encryption, which leaks plaintext equality.

Metadata that remains visible includes: the header (default schema name,
administrator public key), account salts/KDF costs/identities/origins, schema
names and paths, bucket names, record counts, and the sizes and timestamps of
encrypted values. Markers reveal the store kind, format version, cipher and
feature flags. Database file permissions (for example `0600`) remain the
caller's responsibility.

The ledger proves integrity against an attacker without an identity key; a
password holder can produce valid events for that account. The trail detects
interior tampering but cannot by itself detect tail truncation — anchor
`Store.Ledger().Head()` out of band to detect that. A password change starts a
new signing identity and keeps old events verifiable through
`previous_identities`.

## Primitive inventory

| Component | Algorithm | Key source | Notes |
|-----------|-----------|------------|-------|
| Password KDF | Argon2id v0x13 | password + per-account salt | 32-byte output; costs capped |
| KEK | SLIP-0021 | account seed | label `tempest/account/kek/v1` |
| Account identity | SLIP-0010 Ed25519 | account seed | path `m/0'` |
| Master key | CSPRNG | — | 32 random bytes, never stored plaintext |
| Schema seed | CSPRNG | — | 32 random bytes, wrapped with `M` |
| Per-store AEAD key | SLIP-0021 | schema seed | `tempest/<store>/v1` |
| Per-store attestation | SLIP-0010 Ed25519 | schema seed | `m/0'`…`m/6'`, `m/7'` |
| Value encryption | XChaCha20-Poly1305 | per-store secret | 24-byte nonce, 16-byte tag |
| Names/keys | AES-SIV (RFC 5297) | HKDF-SHA256 of per-store secret | 64-byte key, deterministic |
| Field sealing | XChaCha20-Poly1305 | SHA-256 domain-separated field key | per-field ciphertext |
| Grant signature | Ed25519 | administrator identity | deterministic binary message |
| Ledger signature | Ed25519 | account identity | canonical event bytes |
| Ledger chain | SHA-256 | — | genesis `tempest/ledger/v1/genesis` |
| Backup KeyID | SHA-256 | backup key | hex digest, never the key |
| Content dedup | SHA-256 | — | plaintext content hash |
| Compression | Zstandard | — | `ZCMP` envelope, not encryption |
