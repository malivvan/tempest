# system

`system` owns tempest's identity layer: the plaintext header, the account
registry, the grant records, the schema registry, the master key, and the
derivation of every per-store key from a schema seed.

The root `tempest` package uses it when opening a database and when it derives
a schema; the sub-store packages only receive the derived keys through their
`Config` values. Keeping this in one place means the KDF, the key hierarchy and
the flag bits cannot drift between stores.

## Header

`system/header` is the only record read before any key exists:

```text
magic "TEMP" | version(1) | default schema name | administrator public key
```

It is plaintext and holds no secret: the default schema name and the owner's
public identity are public. `ReadHeader` reports `ErrNotInitialized` for a
database that has not been bootstrapped yet.

## Accounts

An account record has a plaintext head and a body holding the master key wrapped
under the account's key-encryption key:

```text
system/accounts/<username>
  headLen(4) | head JSON (version, username, salt, KDF costs, identity, origins)
             | body JSON (wrapped master key)
```

```go
rec, err := system.NewAccount("owner", password, master, kdf, nil)
err = system.CreateAccount(bdb, master, rec)
session, err := system.Authenticate(bdb, "owner", password, origin)
```

The head carries what is needed before any key exists. `Authenticate` derives
the KEK and the identity from the password and opens the wrapped master; a wrong
password reports `ErrAuthFailed` (which wraps `crypto.ErrAuthFailed`), and an
unknown username runs the same KDF and a failing open so the two cases are
indistinguishable. Origin rules allow or deny exact or prefix labels.

`Session` exposes the unwrapped master, the account identity and the verified
grants (`CanRead`/`CanWrite`). `Close` wipes the master.

## Grants

`system/grants/<username>` is one record per account, sealed with the master and
signed by the administrator identity key from the header. `SetGrants` refuses a
signer that is not the administrator; `LoadGrants` verifies the signature and
reports `ErrGrantTampered` instead of returning an edited record.

## Schemas

```text
system/schemas/<name>
  sealed: version, wrapped seed (XChaCha20(master, seed)), attestation key, path
```

`CreateSchema` generates a random seed, wraps it with the master and stores the
schema's attestation public key and optional bucket path. `OpenSchema` loads the
record, unwraps the seed and calls `DeriveSchema`, which produces the `Schema`
value: per-store SLIP-0021 secrets, per-store SLIP-0010 signing keypairs and the
`m/7'` attestation keypair. `DropSchema(name, shred)` destroys the seed and
leaves a tombstone that refuses the name; without `shred` the record is deleted.

## Key derivation

```text
account password ──Argon2id──▶ account seed
   ├── SLIP-0021 tempest/account/kek/v1 ──▶ KEK (wraps the master)
   └── SLIP-10  m/0'                     ──▶ account identity

master key M ── XChaCha20(M, seed) ──▶ each schema's wrapped seed
             ── XChaCha20(KEK, M)   ──▶ each account's wrapped master

schema seed ── system.DeriveFromSeed
   ├── SLIP-0021 tempest/<store>/v1 ──▶ per-store AEAD key
   └── SLIP-10  m/0'…m/7'            ──▶ per-store signing keys; m/7' attests
```

The deterministic AES-SIV domain binds the schema, the store and the
sub-domain: `tempest/<store>/siv/<schema>/<domain>/v1`.

## Flags

`Encrypt*` bits select what is encrypted; `Options.Encrypt` zero means every
component (encryption is on by default; `Plaintext` selects none). `Ledger*` bits
select which stores append to the ledger log; `Options.Ledger` zero means every
store, and `NoLedger` disables it. New flags are always appended, so existing bit
assignments stay stable. `LedgerAll` includes the appended `LedgerSearch` bit.

## Errors

`ErrCorruptStore`, `ErrInvalidPassword`, `ErrInvalidOptions`, `ErrAuthFailed`,
`ErrOriginDenied`, `ErrSchemaNotFound`, `ErrSchemaExists`, `ErrSchemaShredded`,
`ErrGrantTampered` and the account errors are re-exported where the root needs
them. KDF parameters are capped before derivation (`MaxKDFTime`, `MaxKDFMemory`,
`MaxKDFThreads`, with `memory >= 8*threads`) so a tampered head cannot force an
unbounded Argon2id allocation.
