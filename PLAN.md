# Implementation plan — authentication, encryption and schema key domains for tempest

This document is a complete, executable plan. It is written for a coding agent
(e.g. Reasonix + deepseek-flash) to implement phase by phase, each phase landing
as one or a few reviewable commits.

Scope summary:

1. **Pre-release reset.** Remove all versioning, migration and legacy code; the
   single remaining on-disk format becomes `v1`. Every store reads and writes one
   revision, unconditionally. This is permitted to (and should) change the
   encryption and authentication systems for consistency.
2. **Authentication + encryption as one system.** `username + password`
   authentication with optional **origin filters** (an opaque caller-supplied
   label), doubling as the encryption layer and supporting **multiple correct
   username+password combinations**.
3. **`Schema` replaces the variadic `path ...string`** on every store accessor.
   A schema is a database namespace holding a bucket path **and** its derived
   cryptographic keys. Databases have one default schema and may derive
   arbitrarily many more at runtime.
4. **Per-account read/write permissions tied to crypto primitives.**
5. **Ledger refresh.** Sign/verify moves from per-store-derived keys to
   **per-account identity keys**.
6. **AEAD upgrade.** `AES-256-GCM` → `XChaCha20-Poly1305` for encrypted values;
   retain and harden **AES-SIV** for deterministic keys and names.
7. **`store/system` holds most of the new functionality.**

Resolved design decisions (confirmed with the user):

- **Account/key model:** single master + account wrapping.
- **Origin filter:** opaque caller-supplied label (exact/prefix allow/deny).
- **Partitions:** fold into schemas (a schema *is* the key domain; drop = shred).
- **Ledger signing:** per-account identity key.

The `tmp/keeper` reference was read for its envelope/KEK/XChaCha20/audit-epoch
patterns only. It is **not** a dependency: no import, no vendoring, no reuse of
its code; it will be deleted.

---

## Contents

0. [Commit discipline](#0-commit-discipline)
1. [Target architecture](#1-target-architecture)
2. [Key hierarchy and permissions](#2-key-hierarchy-and-permissions)
3. [On-disk layout (target)](#3-on-disk-layout-target)
4. [Phase 0 — versioning reset to a single v1](#4-phase-0--versioning-reset-to-a-single-v1)
5. [Phase 1 — XChaCha20-Poly1305 + AES-SIV hardening](#5-phase-1--xchacha20-poly1305--aes-siv-hardening)
6. [Phase 2 — system: master key and schema registry](#6-phase-2--system-master-key-and-schema-registry)
7. [Phase 3 — system: account registry, authentication, grants](#7-phase-3--system-account-registry-authentication-grants)
8. [Phase 4 — `Schema` replaces the variadic path](#8-phase-4--schema-replaces-the-variadic-path)
9. [Phase 5 — ledger: per-account identity signing](#9-phase-5--ledger-per-account-identity-signing)
10. [Phase 6 — fold partitions into schemas](#10-phase-6--fold-partitions-into-schemas)
11. [Phase 7 — documentation](#11-phase-7--documentation)
12. [Verification](#12-verification)
13. [Risks and open items](#13-risks-and-open-items)
14. [Final step — remove the reference material](#14-final-step--remove-the-reference-material)

---

## 0. Commit discipline

Land the work in small, independently-green commits with descriptive,
imperative messages, one logical change per commit. Reasonable commit points:

- after each phase completes and its tests pass;
- within a phase, after each sub-step that leaves the tree building and green
  (e.g. "swap the AEAD engine", "add the schema registry", "replace the variadic
  path on the record accessor");
- whenever a behavior or format change is complete enough to review on its own.

Use the repository's conventional format (`type(scope): summary`, e.g.
`feat(system):`, `refactor(record):`, `crypto:`, `chore:`), keep the subject
under ~72 characters, and put the *why* in the body when it is not obvious. Do
not commit in-progress scratch, `coverage.out`, database files, or any reference
material copied from `tmp/`.

---

## 1. Target architecture

```
password (per account)
   └─ Argon2id(salt, cost) ──▶ account seed (32 B)
        ├─ SLIP-21 "tempest/account/kek/v1"   ──▶ KEK (32 B)
        └─ SLIP-10 "m/identity'"              ──▶ account ed25519 identity key

master key M (random 32 B, one per database)
   ├─ wraps every schema seed:  XChaCha20(M, schemaSeed)   (system/Schemas)
   └─ wrapped by every account:  XChaCha20(KEK, M)         (system/Accounts/<u>)

schema seed (random 32 B, one per schema)
   └─ system.DeriveFromSeed(schemaSeed)
        ├─ SLIP-21 "tempest/<store>/v1"  ──▶ per-store symmetric AEAD key
        └─ SLIP-10 "m/<n>'"              ──▶ per-store ed25519 keypair
```

Rules:

- **Nothing symmetric is stored in plaintext.** `M` exists only wrapped inside
  account records and as the wrapping key of schema seeds. Schema seeds exist
  only wrapped by `M`.
- **Authentication = key possession.** An account that supplies the right
  `(username, password)` derives its KEK, unwraps `M`, and — for each granted
  schema — unwraps the schema seed and derives the schema's keys. A wrong
  password fails at the XChaCha20 open of `wrapped_master` (auth failure), so
  authentication and encryption are the same operation.
- **Multiple accounts** each wrap `M` (or the schema seeds they are granted),
  so several distinct credentials all open the same database.
- **`system` owns it all:** master/schema/account records, KEK and key
  derivation, `Schema` construction, and authentication.

---

## 2. Key hierarchy and permissions

### 2.1 Master key `M`

- Random 32 bytes, generated once at bootstrap.
- Never persisted in plaintext.
- Wrapped into every account record as `wrapped_master = XChaCha20(KEK, M)`.
- Used (as a symmetric key) to wrap each schema's seed: `wrapped_seed =
  XChaCha20(M, schemaSeed)`.

### 2.2 Schema seed and the `Schema` value

A **schema seed** is a random 32-byte value. Its derived key set is built by
`system.DeriveFromSeed` (already exists) and shaped into the public `Schema`:

```go
// Package tempest.
// Schema is a database namespace. It carries the bucket path and the
// cryptographic keys derived for that namespace.
type Schema struct {
    Name string

    path [][]byte                          // bucket-path segments after each store root
    keys map[string]schemaKey              // keyed by store root ("record", ...)
}

type schemaKey struct {
    Public  ed25519.PublicKey  // SLIP-10 derived, per store
    Private ed25519.PrivateKey // SLIP-10 derived, per store
    Secret  []byte             // SLIP-21 derived symmetric AEAD key, per store
}

// Methods:
func (s *Schema) Path() [][]byte
func (s *Schema) Secret(store string) []byte
func (s *Schema) SigningKey(store string) ed25519.PrivateKey
func (s *Schema) PublicKey(store string) ed25519.PublicKey
```

- The **default schema** is created when the database is opened; its `Schema`
  value is materialized then.
- Additional schemas are derived at runtime via `Store.Schema(name)` (which
  unwraps the schema seed with `M` and calls `DeriveFromSeed`).
- The per-store **ed25519 keypair** is the schema's *attestation* key: it signs
  schema-scoped records (the schema registry entry, the grant records), so
  grants are tamper-evident. The per-store **symmetric secret** is the AEAD key
  for that store's values and for its deterministic-name SIV cipher.

### 2.3 Account, authentication, permissions

```go
// store/system
type Account struct {
    Username   string
    Salt       []byte        // plaintext; needed before the KEK exists
    KDFTime    uint32
    KDFMemory  uint32
    KDFThreads uint8

    Identity   ed25519.PublicKey

    Origins    []OriginRule
    Wrapped    []byte        // XChaCha20(KEK, M) — the sealed body
    Grants     []Grant
}

type OriginRule struct {
    Label  string // exact match, or prefix when Suffix is true
    Suffix bool   // prefix match instead of exact
    Deny   bool   // deny-list entry instead of allow-list
}

type Grant struct {
    Schema string
    Read   bool
    Write  bool
}
```

Permission model (the "tie to crypto" part):

- **Read(schema)** requires (a) the account record carries `grant.read` for that
  schema, and (b) the account can unwrap that schema's seed with `M`
  (possession). Both are cryptographic: the grant is signed (see §2.4), the
  unwrap is an AEAD open.
- **Write(schema)** requires `grant.write` **and** that the acting account signs
  the write (the ledger event carries the account identity signature — §9). An
  unauthorized account cannot produce a signature the verifier accepts.
- **Authentication** is `system.Authenticate(username, password, originLabel)`,
  returning the unlocked `Schema` set (or `ErrAuthFailed`). It must not
  distinguish "unknown username" from "wrong password" (anti-enumeration):
  perform a dummy KDF + open when the username is missing.

### 2.4 Grants are signed

The set of grants and the account's identity are authenticated by a signature
from an administrator key (the owner account's identity key). This makes the
grant list tamper-evident: an attacker who edits `system/Accounts/<u>` cannot
forge a grant without the admin key. The signature is stored in the account
record (`GrantSignature`), or the grants live in a signed `system/Grants` record
keyed by account. Choose the latter (single signed record per account) so the
account record itself stays small.

---

## 3. On-disk layout (target)

```text
system/                              (unencrypted header + sealed registries)
  header                             magic "TEMP" | version(1) | default schema name
  Accounts/<username>                plaintext head (salt, kdf, origins) + sealed body
  Grants/<username>                  sealed: { identity, grants[] } + admin signature
  Schemas/<name>                     sealed: { seed (wrapped by M), attestation pub, ... }
  default                            the default schema name (also in header)

record/ series/ vector/ search/ graphs/ object/ events/ queues/ fstree/
    ... store data, now always under schema-derived keys ...

ledger/                              append-only trace, signed per account (phase 5)

partitions/                          REMOVED (folded into schemas)
```

Notes:

- The current `system/Metadata` (single salt + canary) is **replaced** by the
  `header` + `Accounts` + `Schemas` structure. There is no single password, so
  there is no single canary; each account's `wrapped_master` is its canary.
- `internal/bucket.PARTITIONS` is removed; `partitions/` subtree no longer
  exists. A schema's data lives under the schema's own bucket path (its `path`
  field), not under a `partitions/<id>` prefix, unless the schema's path is
  configured that way.

---

## 4. Phase 0 — versioning reset to a single v1

**Status:** done. `record`, `fstree`, `search`, `vector`, `graphs`, `object` and
the export container each write and accept a single v1; the capability bitmask,
the extra format revisions, the inode-format marker and the legacy migration
readers (`MigrateFromRecord`, `MigrateFromFile`) are gone.

**Goal:** delete every multi-version path, migration and legacy codec so each
store has exactly one `FormatVersion == 1` and writes it unconditionally. The
pre-release flag means breaking old on-disk data is fine.

### 4.1 Inventory of what to collapse

| Store | Today | After |
|---|---|---|
| `record` | `Version "1.0.0"` + `__database/capabilities` bitmask + DENC marker | single v1; drop `capabilities` (features are always present in v1) |
| `fstree` | `FormatVersion` 1, `FormatVersionOutsourced` 2, `FormatVersionSnapshots` 3, `inode_format` gob/binary | single `FormatVersion == 1`; binary inode layout is the only layout; outsourced/snapshots are part of v1 |
| `search` | `__version__` 1–5 (expiry, analyzer, scope, positions) | single v1; all features unconditional |
| `vector` | `CollectionFormatVersion` 1, named 3 | single v1; named/sparse vectors unconditional |
| `graphs` | `FormatVersion` 1, `FormatVersionIndexed` 2 | single v1; property indexes unconditional |
| `object` | mode byte 1–4 (scope, chunked, outsourced) | single v1; all features unconditional |
| `events`, `queues` | format 1 | already single; keep |
| `ledger` | `FormatVersion == 1` | keep |
| export | `exportVersion == 2` | single v1 |

### 4.2 Steps

1. In each store, delete the `raiseVersion`/conditional-format logic and the
   `FormatVersion*` constants above `1`; `checkVersion`/`checkFormatVersion`
   becomes "write `1` if absent, refuse `!= 1`".
2. Remove legacy codecs: the gob inode path (`decodeInode`'s pre-binary branch
   and the `inode_format` marker — binary is the only encoding, so the marker can
   go away too), `search.Reindex`/v1-rebuild paths, `object` v1 record fallback,
   `vector` legacy point codec, `MigrateFromRecord`/`MigrateFromFile` legacy
   layout readers.
3. Remove `record`'s `capabilities` bitmask and its `knownCapabilities` check;
   scope/expiry/history/tombstone/CAS/field-policy are all always-on in v1
   (gated only by `Config` at runtime, not by a persisted bitmask).
4. Remove `exportVersion` branch in `import.go` (accept v1 only).
5. Grep for and remove every `ErrIncompatibleVersion` *acceptance* branch that
   admits an older revision, keeping only "unknown/foreign revision fails".

### 4.3 Acceptance

- `grep -r "FormatVersionOutsourced\|FormatVersionSnapshots\|FormatVersionIndexed\|FormatVersionNamed\|capabilit"` returns nothing.
- Every store opens a fresh DB and reads/writes it with `FormatVersion == 1`.
- Full test suite passes after the mechanical collapse (existing tests that
  asserted multi-version behavior are updated or deleted).

---

## 5. Phase 1 — XChaCha20-Poly1305 + AES-SIV hardening

**Status:** done. The value engine is `AEADEngine` over
`chacha20poly1305.NewX` (24-byte nonce, 16-byte tag); the marker cipher byte is
1 and no legacy cipher id exists. `SIVNameCipher.OpenName` rejects an encoding
shorter than the 16-byte tag before it reaches the cipher, and the tag
comparison stays constant-time. The schema component of the SIV `info` string
is wired with the `Schema` type in Phase 4.

### 5.1 Swap the AEAD engine

File: `internal/crypto/crypto.go` (and `keychain.go`, `marker.go`).

- Add dependency `golang.org/x/crypto/chacha20poly1305` (pure Go, CGO-free, safe
  for the 386/arm/qemu compat matrix). If the project insists on zero external
  crypto deps, vendor `chacha20poly1305` + `internal/poly1305` under
  `internal/crypto/` like `blake2b`; **default: add the module dependency**.
- Replace `AESGCMEngine` with an XChaCha20 engine of the same shape:

```go
const KeySize = 32
const NonceSize = 24 // XChaCha20 nonce

type AEADEngine struct{ aead cipher.AEAD }

func NewAEADEngine(key []byte) (*AEADEngine, error) {
    if len(key) != KeySize { return nil, ... }
    aead, err := chacha20poly1305.NewX(key)
    ...
}
// Encrypt/Decrypt/SealInto/NonceSize/Overhead unchanged; NonceSize()==24, Overhead()==16.
```

- `Keychain` references the renamed engine; `KeySize` stays 32, nonce source
  (`gcmNonces` → `nonces`) now serves 24-byte nonces.
- `marker.go`: the cipher byte becomes `markerCipherXChaCha20Poly1305 = 1`
  (there is no legacy GCM id). Update `EncodeMarker`/`DecodeMarker` accordingly.
- Update the doc comments (package and `AGENTS.md`) that name AES-256-GCM.

### 5.2 AES-SIV hardening (retain)

File: `internal/crypto/siv.go`.

- Keep RFC 5297 AES-SIV (the `SIVEngine`, `SIVNameCipher`, `DeriveSIV`).
- Hardening changes:
  1. Every `NewSIVNameCipher` call already takes a domain `info`; make the info
     explicitly schema- and store-scoped: `tempest/<store>/siv/<schema>/v1`, so a
     name ciphertext can never collide across schemas or stores.
  2. Add a length/tag constant-time check on `OpenName` (already returns
     `ErrAuthFailed` on malformed input; verify and pin with a test).
  3. Document the invariant: AES-SIV is for low-entropy deterministic names/keys
     only; never for free-form values.

### 5.3 Tests

- `internal/crypto`: round-trip, tamper → `ErrAuthFailed`, nonce uniqueness
  under concurrency, keychain fallback, marker cipher byte, SIV cross-domain
  non-collision.
- Full suite: every store still round-trips with the new engine (the store code
  is unchanged because it goes through `Keychain`/`seal`/`open`).

---

## 6. Phase 2 — system: master key and schema registry

**Status:** done. `store/system/master.go` holds `GenerateMasterKey`,
`WrapMaster`/`UnwrapMaster` (a wrong KEK reports `crypto.ErrAuthFailed`), and
the sealed `Schemas/<name>` registry with `CreateSchema`, `LoadSchema`,
`DropSchema` (shred keeps a tombstone), `ListSchemas` and `OpenSchema`.
`store/system/schema.go` holds the `Schema` value and `DeriveSchema`: per-store
SLIP-21 secrets, the per-store SLIP-10 signing keypairs and the dedicated
`m/7'` attestation keypair, plus the schema-store-domain `SIVInfo` string. The
root package aliases the type as `tempest.Schema` in Phase 4.

New file: `store/system/master.go` (master + schema registry) and a reworked
`system.go` header.

### 6.1 Master key

```go
// store/system
func GenerateMasterKey() ([]byte, error)            // 32 random bytes, wiped after use
func WrapMaster(master, kek []byte) ([]byte, error) // XChaCha20(kek, master), nonce||ct||tag
func UnwrapMaster(wrapped, kek []byte) ([]byte, error)
```

`WrapMaster`/`UnwrapMaster` use the `crypto` package's XChaCha20 engine (or a
`crypto.Keychain` over the KEK). `UnwrapMaster` returns `crypto.ErrAuthFailed`
on a wrong KEK (this is the authentication primitive).

### 6.2 Schema registry

```go
// store/system
type SchemaRecord struct {
    Name        string
    Attestation ed25519.PublicKey // schema attestation pub (from its seed)
    WrappedSeed []byte            // XChaCha20(master, schemaSeed)
}

func CreateSchema(bdb *bolt.DB, master []byte, name string) (SchemaRecord, error)
func LoadSchema(bdb *bolt.DB, master []byte, name string) (SchemaRecord, bool, error)
func DropSchema(bdb *bolt.DB, master []byte, name string, shred bool) error
func ListSchemas(bdb *bolt.DB, master []byte) ([]string, error)
```

- `CreateSchema` generates a random schema seed, wraps it with `master`, derives
  the attestation pub (via `DeriveFromSeed` → the schema's per-store keypair, or
  a dedicated `tempest/schema/attestation` SLIP-10 path), and stores the record.
- `DropSchema(shred:true)` deletes the wrapped seed and writes a tombstone so the
  name cannot be reused (crypto-shred: bytes stay, key gone). `shred:false`
  physically deletes the subtree + record (this is the folded-partition behavior
  from Phase 6).
- The default schema is created by the bootstrap path (§7) with name
  `"default"`; its name is recorded in `system/header` and `system/default`.

### 6.3 Schema derivation

```go
// store/system
func DeriveSchema(schemaSeed []byte, name string, path [][]byte) (*Schema, error)
```

This wraps `DeriveFromSeed(schemaSeed)` into the root `Schema` type: per-store
symmetric secrets (SLIP-21 labels) and per-store ed25519 keypairs (SLIP-10
paths). The `Schema` type itself lives in the root package (`tempest`); system
exports the derivation and the registry.

### 6.4 Tests

- `TestMasterWrapUnwrap`, `TestWrongKEKFails`, `TestSchemaRegistryCreateLoadDrop`,
  `TestSchemaShredLeavesTombstone`, `TestSchemaDerivationIsDeterministic`.

---

## 7. Phase 3 — system: account registry, authentication, grants

**Status:** done. `store/system/header.go` writes the plaintext `TEMP` header
(default schema name + administrator public key) and refuses a second
bootstrap; `store/system/account.go` holds `Account` with a plaintext head
(salt, KDF costs, public identity, origin rules) and a KEK-wrapped master,
`DeriveAccountKeys`, `NewAccount`, `CreateAccount`, `LoadAccount`,
`DeleteAccount`, `ListAccounts`, `Authenticate` (a missing username runs the
same KDF and a failing open, so it is indistinguishable from a wrong password),
the origin filter and the `Session` with `CanRead`/`CanWrite`, plus
`Bootstrap`; `store/system/grants.go` stores one administrator-signed,
master-sealed grant record per account and verifies the signature on load.
Tests cover wrong password, unknown user, origin allow/deny, multiple accounts
sharing one master, grant tampering and last-account deletion.

New file: `store/system/account.go`.

### 7.1 Account record + bootstrap

```go
// store/system
func CreateAccount(bdb *bolt.DB, master []byte, rec Account) error  // owner bootstrap or admin add
func LoadAccount(bdb *bolt.DB, username string) (Account, bool, error)
func DeleteAccount(bdb *bolt.DB, username string) error
func ListAccounts(bdb *bolt.DB) ([]string, error)

func Authenticate(bdb *bolt.DB, username, password, originLabel string) (*Session, error)
```

- `Account` has a plaintext head (`Salt`, `KDFTime/Memory/Threads`, `Origins`)
  and a sealed body (`Wrapped = XChaCha20(KEK, M)`), so the KDF parameters are
  readable before the KEK exists but the key material and grants are not.
- `KEK = DeriveKEK(password, salt, kdf)`:

```go
func DeriveAccountKeys(password string, salt []byte, time, memory uint32, threads uint8) (kek []byte, identity ed25519.PrivateKey, err error)
// Argon2id(password, salt) → seed
//   kek      = SLIP-21 derive(seed, "tempest/account/kek/v1")
//   identity = SLIP-10 derive(seed, "m/identity'")
```

- **Bootstrap** (first open): the caller supplies the owner `(username, password)`;
  `system.Bootstrap` generates `M`, generates the default schema seed + wraps it
  with `M`, writes the owner account (`wrapped_master = WrapMaster(M, KEK)`), and
  writes the default schema grant (`read+write`).

### 7.2 Authentication

`Authenticate`:

1. Load the account record by username.
2. Derive `(kek, identity)` from `password` + the record's salt/KDF.
3. `UnwrapMaster(rec.Wrapped, kek)` — success proves the password; failure →
   `ErrAuthFailed`. When the username does not exist, run a **dummy** KDF + open
   over a fixed salt so the timing/behavior matches (anti-enumeration, CWE-204).
4. Check `originLabel` against `rec.Origins` (allow/deny, exact/prefix). A
   mismatch → `ErrOriginDenied`.
5. Build the `Session`: `{ account, master M, grants }`. The caller uses it to
   derive the granted schemas (Phase 4).

### 7.3 Grants (signed)

```go
// store/system
type GrantRecord struct {
    Identity ed25519.PublicKey
    Grants   []Grant // per schema: read/write
}
func SetGrants(bdb *bolt.DB, admin ed25519.PrivateKey, username string, g GrantRecord) error
func LoadGrants(bdb *bolt.DB, username string) (GrantRecord, bool, error)
```

- `SetGrants` signs `GrantRecord` with the admin identity key; `LoadGrants`
  verifies the signature before returning (tamper-evident). The verifier's admin
  public key is stored in `system/header` at bootstrap.
- Enforcement: `Session.CanRead(schema)`, `Session.CanWrite(schema)` consult the
  verified grants.

### 7.4 Tests

- `TestAuthenticateWrongPassword`, `TestAuthenticateUnknownUserIsIndistinguishable`
  (timing/result parity), `TestAuthenticateOriginFilter`, `TestMultipleAccounts`,
  `TestGrantsTamperFails`, `TestBootstrapOwner`.

---

## 8. Phase 4 — `Schema` replaces the variadic path

**Status:** done. `tempest.Open` now bootstraps the first account or
authenticates an existing one, holds the unwrapped master key and the default
schema. Every accessor takes `*Schema` (nil selects the default), opens the
schema's sub-stores lazily and caches them; `DefaultSchema`, `Schema(name)`,
`Schemas` and `CreateSchema(name, path...)` replace the variadic path. A schema
keeps its bucket path in the registry record, and the deterministic SIV domains
are now `tempest/<store>/siv/<schema>/<domain>/v1`. Partitions are folded into
schemas (Phase 6), the single-password `Metadata` record, `LoadOrCreate` and
the pending-rotation record are removed, and `VerifyBackup` verifies through
the account/schema path. `Rotate` changes the administrator account password
and re-signs every grant; the master and schema seeds stay valid, so no value
is re-encrypted (see the Phase 6 note on master rotation).

### 8.1 Root surface

`tempest.go`:

```go
// DefaultSchema returns the schema created at open.
func (s *Store) DefaultSchema() *Schema
// Schema returns a derived schema by name, unwrapping its seed with the
// authenticated master. Requires an authenticated session (the root store holds
// the master M only after Authenticate).
func (s *Store) Schema(name string) (*Schema, error)
// Schemas lists the names.
func (s *Store) Schemas() ([]string, error)
```

Every accessor changes from `path ...string` to `schema *Schema`:

```go
func (s *Store) Record(schema *Schema) *record.Store
func (s *Store) Fstree(schema *Schema) *fstree.Store
func (s *Store) Series(schema *Schema) *series.Store
func (s *Store) Vector(schema *Schema) *vector.Store
func (s *Store) Search(schema *Schema) *search.Store
func (s *Store) Graphs(schema *Schema) *graphs.Store
func (s *Store) Objects(schema *Schema) *object.Store
func (s *Store) Events(schema *Schema) *events.Store
func (s *Store) Queues(schema *Schema) *queues.Store
```

A nil `schema` means the default schema.

### 8.2 Sub-store opening

The root no longer opens each sub-store once with fixed keys. Instead:

- The root holds the master `M` (after authenticate) and a cache
  `schemas map[string]*Schema` plus `handles map[string]*storeHandle`.
- Opening a store for a schema lazily opens that sub-store with
  `Config{Secret: schema.Secret(store), ...}` and the schema's `path` as the
  extra root segments. The per-store `WithRoot(parts ...string)` remains the
  low-level primitive; the root composes `schema.path` through it.
- Each sub-store `Config` gains the schema's **signing key** where it needs to
  sign (currently the ledger sink is wired at the root, not per store — see
  Phase 5; the per-store signing key is used for schema attestation only).

### 8.3 Per-store `Config`/`WithRoot`

- Keep `WithRoot(parts ...string)` but re-expose it via the schema path; remove
  the exported `path ...string` accessor in `store/store.go`'s `Manager`
  (`Manager.Record(path ...string)` → `Manager.Record(schema *Schema)`), and the
  package-level `Record(...)` helpers become schema-taking.

### 8.4 Tests

- `TestDefaultSchemaAtOpen`, `TestDeriveSchemaAtRuntime`, `TestSchemaPathIsolation`
  (two schemas never read each other's data), `TestAccessorTakesSchema`.

---

## 9. Phase 5 — ledger: per-account identity signing

**Status:** done. `ledger.Event` carries `Account`, `Identity` and `Schema`;
`Recorder` signs every event with the authenticated account identity and stamps
the account and schema. `Verify` takes an `Authorizer` (identity, schema) that
checks the event's identity may write its schema, then verifies the signature
against that identity. `Store.VerifyTrace` builds the authorizer from the
account registry and its verified grants, including the identities an account
used before a password change (`Account.PreviousIdentities`), so history stays
verifiable without rewriting it. `ReSign` and the per-store trace key
derivation are gone. Signatures are per account, so independent databases (for
example cluster replicas) record different chain tips by design.

### 9.1 Sign with the account identity

`store/ledger/trace.go`:

- Remove the per-store SLIP-10 trace key derivation (`TracePath*` in
  `system.go`) and the `keys map[string]ed25519.PrivateKey` keyed by store.
- `Recorder` holds a single signing key (the acting account's identity private
  key) and the account identity pub is embedded in each `Event`:

```go
type Event struct {
    Seq      uint64 `json:"seq"`
    Account  string `json:"account"`        // username
    Identity ed25519.PublicKey `json:"identity"` // signer pub (for verify)
    Schema   string `json:"schema"`
    Store    string `json:"store"`
    Op       string `json:"op"`
    Entity   string `json:"entity"`
    Digest   []byte `json:"digest,omitempty"`
    At       int64  `json:"at"`
    PrevHash []byte `json:"prev"`
}
```

- `Recorder.Record(entry)` signs with the current identity key; the root binds
  the recorder to the authenticated session's identity key, and sets `SetNow`
  as today for deterministic replication.

### 9.2 Verify against an authorization table

`store/ledger/trace.go` `Verify`:

- Instead of `map[string]ed25519.PublicKey` keyed by store, take an
  **authorization lookup**: `func(identity ed25519.PublicKey) (pub ed25519.PublicKey, ok bool)` —
  or a `map[ed25519.PublicKey]ed25519.PublicKey` from `system`'s grants.
- For each event, resolve the account by `Identity`, fetch the grant for
  `event.Schema`, require `write`, and verify the signature. This is what makes
  **write permission a cryptographic check**.
- `Store.VerifyTrace()` builds the lookup from `system.LoadGrants` across all
  accounts (or a cached identity→pub index).

### 9.3 Rotation / re-sign

- Account identity keys are derived from the password; a password change
  produces a new identity. `ReSign` (rotation) re-signs events with the new
  identity key; the epoch-boundary pattern from the keeper reference (a
  checkpoint event wrapping the new key) is the optional smoother — **decide and
  document** whether password change re-signs in place or appends a checkpoint.
- `ReSign(b, keys)` signature changes to take identity keys; the anchor/prune
  logic (`query.go`, `compact.go`) is reviewed for the new `Event` fields.

### 9.4 Tests

- `TestTraceSignedPerAccount`, `TestTraceRejectsUnauthorizedWriter`,
  `TestTraceVerifyWithAuthorizationTable`, `TestTraceReSignOnIdentityChange`.

---

## 10. Phase 6 — fold partitions into schemas

**Status:** done, with one deliberate deviation. The partition API, its system
registry, `internal.PARTITIONS` and the partition tests are removed (in the
Phase 4 commit); crypto-shredding is `system.DropSchema(name, shred: true)`,
which destroys the wrapped seed and keeps a tombstone that refuses the name.
`TestSchemaShredLeavesTombstone` covers both properties.

`Store.Rotate` rotates the **administrator account password**, not the master
`M`. Rotating `M` as §10.2 describes is not implementable with this key model:
every account stores `XChaCha20(KEK, M)` and the KEKs exist only while their
passwords are supplied, so re-wrapping `M` for every account needs every
account's password. Rotating the account identity instead re-signs the grants
and the header in one transaction; `M` and every schema seed stay valid, so no
value is re-encrypted and all schemas remain readable. Rotating the data keys
themselves (the meaningful re-key) is a schema-seed operation that needs no
account involvement and is the documented next step if it is required.

### 10.1 Remove the partition API

- Delete `store/system/partition.go`, `partition_test.go`, `internal/bucket.PARTITIONS`,
  and the `partitions/` handling in the root `tempest.go` (`Partition`,
  `DropPartition`, `RotatePartition`, `Partitions`).
- Crypto-shredding is now `DropSchema(name, shred:true)` (§6.2): it deletes the
  wrapped schema seed (the key is gone, bytes remain) and refuses the name.

### 10.2 Rotation rework

- `Store.Rotate` (root, `store/system/rotation.go`) now rotates the **master**
  `M`: derive the new master, re-wrap every schema seed (`XChaCha20(newM, seed)`)
  and every account's `wrapped_master` (`XChaCha20(kek, newM)`), then re-key the
  schema data via each store's `RotateAll`. Keep the pending-record crash-safety
  pattern, updated for the master (the pending record stores the new master
  wrapped by the old master).

### 10.3 Tests

- `TestDropSchemaShred`, `TestSchemaNameCannotBeReusedAfterShred`,
  `TestRotateMasterReWrapsSchemasAndAccounts`.

---

## 11. Phase 7 — documentation

**Status:** done. README.md now describes accounts, schemas and the
`Record(schema)` accessors, names XChaCha20-Poly1305 and the zero-value
Encrypt/Trace semantics, and uses `MigrationSchema` for application migrations.
AGENTS.md documents the header/accounts/grants/schemas layout, the
master/KEK/schema key hierarchy, the schema-scoped SIV domains, the
per-account-identity ledger, the account-password rotation and the single-v1
format. store/system/README.md and store/ledger/README.md are rewritten for the
account and identity model. The per-store package guides and the migration and
export sections were updated where they named the removed APIs.

Update in the same change, per the doc conventions:

- `README.md`: new "Authentication, accounts and schemas" section (multi-account
  auth, origin labels, schemas, permissions), the XChaCha20 + AES-SIV threat
  model, and the removal of the single-password flow.
- `AGENTS.md`: rewrite the "Encryption internals" section (master/KEK/schema
  hierarchy, per-account identity ledger), the key-derivation diagram, the
  bucket registry (`PARTITIONS` removed), and the versioning section (single v1).
- `store/system/README.md`, `store/ledger/README.md`, per-store guides: reflect
  the schema-taking accessors and the single-v1 format.

---

## 12. Verification

```sh
test -z "$(gofmt -l .)"
go vet ./...
go build ./...
CGO_ENABLED=0 go build ./...
go test -count=1 -timeout 300s ./...
CGO_ENABLED=0 go test -count=1 -timeout 300s ./...
go test -race -count=1 -timeout 600s ./...
CGO_ENABLED=0 GOARCH=386 go vet ./...
CGO_ENABLED=0 GOARCH=386 go test -count=1 -timeout 600s ./...
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
go mod tidy -diff
```

Security-specific checks: tamper tests (`ErrAuthFailed`), anti-enumeration test,
grant-tamper test, cross-schema isolation test, and a fuzz test for
`SIVNameCipher` and the XChaCha20 engine.

---

## 13. Risks and open items

1. **Per-schema read isolation strength.** With "single master + account
   wrapping", the account record wraps `M`; the signed grant list enforces which
   schemas an account may use, and reads additionally require unwrapping the
   schema seed (possession via `M`). True *independent* per-schema key isolation
   (each account wrapping only the granted schema seeds, not `M`) is a documented
   hardening option; if desired, move `wrapped_master` to owner-only and wrap
   per-schema seeds per account. **This is the one place the chosen model leans
   on signed grants rather than pure key possession for read gating.**
2. **Identity key vs password change.** Identity is derived from the password;
   changing a password changes the ledger identity. Decide: re-sign in place, or
   emit a keeper-style key-rotation checkpoint. Recommended: checkpoint
   (preserves history without rewriting).
3. **Key hygiene.** tempest wipes byte slices manually; the keeper reference uses
   `memguard`. Adopting memguard (mlock + zeroing) is optional hardening; the plan
   keeps the existing `wipe()` approach unless the team wants the dependency.
4. **Vendoring `chacha20poly1305` vs a module dependency.** Default: add
   `golang.org/x/crypto` (pure Go, CGO-free). Vendoring `chacha20poly1305` +
   `internal/poly1305` is the zero-dependency alternative.
5. **`Schema` per-store ed25519 keypair** is retained for schema attestation and
   grant signing; the ledger uses the account identity instead. Confirm this
   split is acceptable (it is the natural consequence of the per-account-identity
   decision).
6. **On-disk break.** All existing databases become unreadable after Phase 0/1;
   this is accepted (pre-release). No migration path is provided by design.

---

## 14. Final step — remove the reference material

As the **very last** step of this plan, delete the `tmp/` directory (the
`agberohq/keeper` reference and any other material placed there during
planning). It is not part of the repository, must never be committed, and no
part of this work depends on it:

```sh
rm -rf tmp
git status          # confirm tmp/ is gone and nothing else is dirty
git commit -m "chore: remove the tmp reference directory"   # only if it was tracked
```

If `tmp/` was never tracked, the directory is simply removed from the working
tree and no commit is needed.
