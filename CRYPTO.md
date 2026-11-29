# CRYPTO.md

This document is the reference for everything cryptographic in tempest:
primitives, key hierarchy, key derivation, on-disk cryptographic formats,
signing, authentication, rotation and the threat model. It describes the
current build only; tempest is pre-release and every on-disk format has a single
version.

The implementation lives in `internal/crypto` (primitives and helpers),
`store/system` (the header, the rotation checkpoint, the flag vocabulary and
key derivation) and
`store/ledger` (signed append-only log). The stores consume the derived keys
through their `Config` values; they never derive keys themselves.

## Contents

1. [Primitives](#primitives)
2. [Key hierarchy](#key-hierarchy)
3. [Password KDF](#password-kdf)
4. [Key derivation](#key-derivation)
5. [Store header and authentication](#store-header-and-authentication)
6. [Platform factor](#platform-factor)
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
| Signing | Ed25519 | 32-byte public key, 64-byte private key, 64-byte signature | ledger events |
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

One public secret, two optional factors, one seed per database:

```text
optional password                  optional platform secret
   │  Argon2id(header salt, costs)     │  TPM-sealed blob in the header
   ▼                                   │  (or the BIP39 phrase that reproduces it)
password key (32 B)                    │  platform secret (32 B)
   └──────────────┬────────────────────┘
                  ▼
header secret (32 B, random, plaintext, once per database)
   │  HKDF-SHA256(ikm = secret, salt = mode tag || present factors,
   │              info = "tempest/store/seed/v1")
   ▼
store seed (32 B)
   └── system.DeriveFromSeed
        ├── SLIP-0021 "tempest/<store>/v1"  → per-store AES key
        └── SLIP-0010  m/0'                 → the ledger identity
```

The HKDF salt starts with a mode byte (`0x01` password, `0x02` platform, `0x03`
both) followed by each present 32-byte factor, so the four combinations derive
four different seeds and the order is never ambiguous.

- **Nothing that decrypts data is stored in plaintext.** The header holds the
  secret and, with a password, its public KDF parameters and the sealed canary.
- **The seed never appears on disk.** It exists only in the process that just
  derived it, and `Store.Rotate` re-derives it when a factor changes.
- **Authentication is key possession.** A correct password derives the expected
  seed, which opens the canary; a wrong one derives a different seed and the
  AEAD open fails with `crypto.ErrAuthFailed`.
- **Without either factor there is no secret input.** The seed follows from the
  public header, so the file is the key: the header documents this as
  obfuscation rather than confidentiality. The platform factor closes that gap
  the way the password does, with a secret the machine holds.

## Password KDF

A password is stretched with **Argon2id** (`system.KDFKey` →
`crypto.IDKey`) to a 32-byte password key. The salt is 16 random bytes per
database (`system.SaltSize`), stored in the header because it is needed before
the password key exists.

| Set | Time | Memory | Threads | Use |
|-----|------|--------|---------|-----|
| `FastKDF*` | 1 | 64 MiB | 1 | Tests and short-lived development data |
| `DefaultKDF*` | 3 | 64 MiB | 4 | New passwords (RFC 9106 second recommendation) |
| `StrongKDF*` | 4 | 256 MiB | 8 | High-value secrets on capable hardware |

Validation (`system.ValidateKDFParams`) rejects partial settings and caps the
parameters before deriving: `time <= 100`, `memory <= 1 GiB`,
`threads <= 64`, and `memory >= 8*threads`. A tampered header therefore cannot
make Argon2id allocate unbounded memory.

`tempest.Options.KDFTime`, `KDFMemory` and `KDFThreads` apply when a password is
set on a new store or added later; a store that already has a password always
uses its stored costs.

## Key derivation

### Labels and paths

SLIP-0021 labels are fixed `/v1` domains. Changing one changes every key it
derives:

| Store | Label | Per-store key |
|-------|-------|---------------|
| canary | `tempest/canary/v1` | `Keys.Canary` |
| record | `tempest/db/v1` | `Keys.Record` |
| fstree | `tempest/fs/v1` | `Keys.FSTree` |
| series | `tempest/ts/v1` | `Keys.Series` |
| vector | `tempest/vec/v1` | `Keys.Vector` |
| search | `tempest/fts/v1` | `Keys.Search` |
| graphs | `tempest/graphs/v1` | `Keys.Graphs` |
| object | `tempest/object/v1` | `Keys.Object` |
| events | `tempest/events/v1` | `Keys.Events` |
| queues | `tempest/queues/v1` | `Keys.Queues` |

`system.DeriveFromSeed(seed)` builds a `Keys` value from a 32-byte seed: ten
SLIP-0021 keys, one per store plus the canary key. It accepts any 32-byte seed,
which is what makes the derivation testable in isolation.

The canary key seals the header canary. The ledger identity is the only
asymmetric key the root derives:

```go
pub, priv, err := ledger.DeriveKey(seed, system.StoreIdentityPath) // m/0'
```

It is SLIP-0010 hardened derivation from the same seed
(`ledger.DeriveKey`), so the identity rotates with the password. A store that
has rotated keeps signing with the new identity and treats the ones in the
header's `PreviousIdentities` as valid for older events.

## Store header and authentication

### Header

`system/header` is the only record read before any key exists, and it is
plaintext:

```text
"TEMP"(4) | version(1) | flags(1) | secret(32)
          | saltLen(1) | salt | time(4) | memory(4) | threads(1)
          | pcrCount(1) | pcrs(int8 each) | platformSealedLen(2) | platformSealed
          | canaryLen(2) | canary
          | prevCount(2) | previous identities (32 B each)
```

- `flags` has two defined bits: whether the store has a password, and whether
  it has a platform factor.
- `secret` is a random 32-byte value generated when the database is created. It
  is public, and it is the baseline every derivation starts from.
- `salt`, `time`, `memory` and `threads` are present only when a password is
  set: they are needed before the password key exists, so they cannot be secret.
- `pcrs` and `platformSealed` are present only with the platform factor: the PCR
  binding the blob was sealed under and the TPM-sealed secret. Together they are
  the only copy of the platform secret on disk, and they are ciphertext.
- `canary` is the sealed authentication record described below.
- `previous identities` are the ledger identities used before past password
  changes.

A malformed record fails with `ErrCorruptHeader`, and a second bootstrap fails
with `ErrAlreadyInitialized`.

### Bootstrapping

The first `tempest.Open` on a database with no header:

1. generates the 32-byte secret (`system.NewSecret`);
2. derives the store seed with `system.DeriveStoreSeed`, mixing in the Argon2id
   password key when `Options.Password` is set;
3. seals the canary with a key derived from that seed;
4. writes the header.

`tempest.Open` on an existing database re-derives the seed the same way, so the
supplied password has to match the one the header was written with. A password
can be added to a passwordless store later with `Store.Rotate`; that is a
complete re-key, because the seed changes.

### The canary

```go
plain := system.CanaryPlaintext(header.Password, header.Platform) // "tempest/store/v1/0x03"
err := system.VerifyStoreCanary(seed, header.Password, header.Platform, header.Canary)
```

The canary plaintext binds both factor bits (`0x01` password, `0x02` platform),
so a canary taken from a passwordless store cannot be replayed into one that
expects a password, and a store that requires the platform factor cannot be
opened by leaving it out. A wrong factor derives a different seed, the AEAD open
fails with `crypto.ErrAuthFailed`, and `tempest.Open` reports
`ErrInvalidPassword`: authentication and decryption are one operation. There is
no username, so there is nothing to enumerate.

A store with neither factor verifies the canary with the seed derived from the
public secret, which is why anyone holding the file can open it.

### What the header reveals

The secret, the salt and the KDF costs are public by construction. The canary
and the stored data are ciphertext. The file therefore reveals that a tempest
store exists, whether it has a password, its Argon2id costs and the ledger
identities it has used — but nothing that helps derive the seed without the
password.

### Losing the password

There is no recovery path and no back door. The seed is not stored anywhere it
could be recovered from, and every per-store key derives from it, so a lost
password means every encrypted value is permanently unreadable while its bytes
stay on disk. Back up the password with the data, and note that a passwordless
store's seed follows from the file itself.

## Platform factor

The platform factor makes the seed depend on the machine as well as on
knowledge (the password). It is a random 32-byte secret sealed to the local TPM
under a storage primary key (`TPM_RH_OWNER`, the TCG ECC SRK template).

```text
enable:
  platformSecret ← CSPRNG(32)
  mnemonic       ← BIP39(platformSecret)      shown once, never stored
  sealed         ← TPM2_Create(SRK, platformSecret, authPolicy = PCR policy)
  header         ← flags |= platform, pcrCount, pcrs, sealed

open:
  platformSecret ← TPM2_Unseal(TPM2_Load(SRK, sealed))   or  BIP39(mnemonic)
  seed           ← HKDF-SHA256(secret, mode || factors, "tempest/store/seed/v1")
```

- **The secret is never stored in the clear.** The header keeps the sealed blob;
  the phrase exists only in the caller's hands, handed to
  `Options.Platform.Mnemonic` (or returned by `Store.EnablePlatform`) exactly
  once, at generation time.
- **The mnemonic is the secret.** `bip39.NewMnemonic` and
  `bip39.EntropyFromMnemonic` map 256 bits to 24 words and back with no BIP39
  passphrase, so the phrase reproduces the exact 32 bytes. It is not a weaker
  recovery path: it is the same key material, and losing it means losing the
  factor.
- **The blob is TPM-bound.** The private half is sealed under that TPM's SRK
  primary seed, so it does not unseal elsewhere. Moving or recovering a store is
  the phrase's job, and `Store.ReSealPlatform` re-seals the recovered secret to
  the new TPM without touching the seed.
- **PCR binding is opt-in measured-boot evidence.** With `PCRs` the auth policy
  is a `TPM2_PolicyPCR` digest over the selected registers, computed through a
  trial session at seal time and recorded in the blob. Any change to those
  registers makes the policy check fail, so the secret stops unsealing until the
  phrase is used and the blob re-sealed. Without `PCRs` the policy is empty and
  the TPM is a key store, not a boot measurement — say so, never the reverse.
- **Failures are distinguishable.** A store that needs its factor and cannot
  unseal it reports `ErrPlatformUnavailable`, so a caller knows to ask for the
  phrase instead of assuming a wrong password.
- **Device access is OS policy.** The client is pure Go and talks to
  `/dev/tpmrm0` (the kernel resource manager, least privilege) or `/dev/tpm0`.
  It needs no root and no daemon; the caller needs read/write on the node.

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

`tempest.Options.Encrypt` selects components. **`EncryptAll` is the zero value**
and means every component; `EncryptNone` is the maximum `uint16` and means none;
any other value selects the components whose bits are set. The selection is per open and is not persisted: each store's marker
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
- Bucket names and the type-layout fingerprint remain readable.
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

- `EncryptGraphValues` seals the binco node/edge records and closed versions;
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

`record.Config.Fields` applies a per-field policy at the serializer seam:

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
    Identity ed25519.PublicKey
    Store    string
    Op       string
    Entity   string
    Digest   []byte   // SHA-256 of the written payload, nil for deletes
    At       int64    // UnixNano
    PrevHash []byte
}
```

The event is encoded with the package's deterministic positional encoder: field
order is part of the format, there are no maps, and there is no insignificant
padding. **The encoded bytes are the bytes signed and stored**:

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

`ledger.NewRecorder(db, identity)` signs every event with the store's ledger
identity, which is derived from the store seed at `m/0'`. `SetNow` pins the
clock for a replicated FSM so every replica signs the same instant.

`Entry` (store, op, entity, digest, at) is the raw material the sub-stores
report after a committed write. The recorder appends the event in its own short
write transaction, after the data commit.

### Verification

`ledger.Verify(db, identities...)` replays the chain:

1. `Seq` must increase by one from the start/anchor.
2. The event's `Identity` must be one of the accepted identities. The root
   accepts the current ledger identity and every identity a previous password
   left in the header's `PreviousIdentities`.
3. `Ed25519.Verify(event.Identity, encoded, signature)` must pass.
4. `PrevHash` must equal the previous encoded event's SHA-256.

It returns the event count and tip. A missing log is `ledger.ErrNoLog`.

The ledger is enabled per open with `Options.Ledger`; `LedgerAll` is the zero
value and records every store, `LedgerNone` is the maximum `uint16` and disables
it, and any other value selects the stores whose bits are set. The flags are not
persisted.

## Rotation

### Factor rotation

`Store.Rotate(ctx, RotateOptions{CurrentPassword, NewPassword, KDFTime, KDFMemory, KDFThreads, Platform, PlatformSecret, Verify})`
adds, changes or removes the store's password and its platform factor:

1. Takes `txMu` with `TryLock` (`ErrRotateInTransaction` inside a transaction).
2. Derives the current seed from the header and `CurrentPassword`, and verifies
   the canary, so the caller has to prove the old password.
3. Optionally runs `VerifyAll` on every encrypted store.
4. Prepares the next header and seed: a new salt and the requested costs, or no
   password at all.
5. Writes the checkpoint (`system/pending_rotation`): the next header plus old
   and new seeds, each sealed with the other seed's canary key.
6. Re-keys every encrypted sub-store from the old key set to the new one.
7. Writes the new header, deletes the checkpoint and reopens the sub-stores with
   the new keys.

Because the seed changes, **every encrypted value is re-encrypted**; the header
secret does not change.

The platform factor follows the same path. `RotateOptions.Platform.Enabled`
adds it (generating and sealing a secret, and handing the phrase to
`Mnemonic`) or removes it; `PCRs` re-seals under a new binding. Two cases skip
the re-key because the seed does not move: a seal-only change (the same secret
under a new PCR binding, or a secret the caller recovered), and a rotation that
repeats the current password, which keeps its salt and costs. Those write the
header and leave every sub-store alone. The ledger identity also changes, so events signed after
the rotation use the new key and the header keeps the old ones in
`PreviousIdentities`.

The checkpoint makes the operation restartable: a crash between steps 5 and 7
leaves `ErrRotationIncomplete`, and reopening with either password finds the
checkpoint, finishes the re-key (each store is probed by opening it with the new
key and running `VerifyAll`, so a store already rewritten is left alone) and
commits the pending header.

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
- `VerifyBackup` reopens the copy read-only, derives the seed from the copy's
  own header and verifies its canary, then validates each sub-store's marker and
  version without writing. The manifest records the encryption selection
  `Store.Flags()` reports.
- `BackupFileWithKey` produces a backup under a different password: it copies
  the image and re-keys the copy through the password-rotation path. The derived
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
  `runtime.KeepAlive`). `tempest.Open` wipes the temporary `Keys` once the
  sub-stores have copied the keys they need.
- `tempest.Store.Close` wipes the store seed and the ledger identity and clears
  the sub-store accessors.
- The password is a Go string and cannot be reliably wiped; temporary `[]byte`
  copies are wiped after KDF use. Keep passwords out of long-lived state, logs
  and crash reports.
- The store seed is held in memory while the store is open; it is not
  memory-locked. A passwordless store has no secret state at all: its seed is
  recomputable from the file.
- Nonces come from `crypto/rand` (buffered, not reused). The AEAD tag is 16
  bytes; the SIV tag is 16 bytes.
- Constant-time comparisons are used for the SIV tag. Ed25519 verification is
  the standard constant-time implementation.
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

Metadata that remains visible includes: the header (the 32-byte secret, whether
a password or platform factor is set, the salt and costs, the PCR list, the
sealed blob, the canary and the previous ledger identities), bucket names,
record counts, and the sizes and timestamps of encrypted values. A store with
neither factor is not confidential at all: its seed follows from the header.

The platform factor adds possession of the machine, not secrecy from it:

- without PCR binding the TPM will unseal the secret on any boot of that
  machine, so the factor defends against a copied file, not against code
  running as a user who can reach the TPM device;
- with PCR binding it also refuses once the measured boot state changes, which
  is tamper evidence, not tamper prevention;
- the recovery phrase is the full 256-bit secret: anyone who reads it holds the
  factor, so treat it exactly like the key it is;
- a store opened through the phrase is served without the TPM's protection for
  that session. Markers reveal the store kind, format version, cipher and
feature flags. Database file permissions (for example `0600`) remain the
caller's responsibility.

The ledger proves integrity against an attacker without the identity key; a
password holder can produce valid events for that store. The trail detects
interior tampering but cannot by itself detect tail truncation — anchor
`Store.Ledger().Head()` out of band to detect that. A password change starts a
new signing identity and keeps old events verifiable through
`previous_identities`.

## Primitive inventory

| Component | Algorithm | Key source | Notes |
|-----------|-----------|------------|-------|
| Password KDF | Argon2id v0x13 | password + per-store salt | 32-byte output; costs capped |
| Store secret | CSPRNG | — | 32 random bytes in the plaintext header |
| Store seed | HKDF-SHA256 | secret, salted with the password key | label `tempest/store/seed/v1` |
| Header canary | XChaCha20-Poly1305 | key derived from the store seed | binds both factor bits |
| Platform seal | TPM 2.0 (`TPM2_Create`/`Load`/`Unseal`) | SRK under `TPM_RH_OWNER` | optional `TPM2_PolicyPCR` auth policy |
| Platform secret | CSPRNG | — | 32 random bytes, sealed to the TPM only |
| Recovery phrase | BIP39 (256-bit) | — | 24 words, entropy ↔ mnemonic, no passphrase |
| Per-store AEAD key | SLIP-0021 | store seed | `tempest/<store>/v1` |
| Ledger identity | SLIP-0010 Ed25519 | store seed | path `m/0'` |
| Value encryption | XChaCha20-Poly1305 | per-store secret | 24-byte nonce, 16-byte tag |
| Names/keys | AES-SIV (RFC 5297) | HKDF-SHA256 of per-store secret | 64-byte key, deterministic |
| Field sealing | XChaCha20-Poly1305 | SHA-256 domain-separated field key | per-field ciphertext |
| Ledger signature | Ed25519 | store ledger identity | canonical event bytes |
| Ledger chain | SHA-256 | — | genesis `tempest/ledger/v1/genesis` |
| Backup KeyID | SHA-256 | backup key | hex digest, never the key |
| Content dedup | SHA-256 | — | plaintext content hash |
| Compression | Zstandard | — | `ZCMP` envelope, not encryption |
