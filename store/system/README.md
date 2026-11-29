# system

`system` owns tempest's header: the unencrypted store secret, the optional
Argon2id password settings, the encryption and ledger flag vocabulary, and the
derivation of every per-store key from the store seed.

The root `tempest` package uses it when it opens a database; the sub-store
packages only receive the derived keys through their `Config` values. Keeping
this in one place means the KDF, the key hierarchy and the flag bits cannot
drift between stores.

## Header

`system/header` is the only record read before any key exists:

```text
magic "TEMP"(4) | version(1) | flags(1) | secret(32)
                | salt length(1) | salt | time(4) | memory(4) | threads(1)
                | canary length(2) | canary
                | identity count(2) | previous identities (32 bytes each)
```

The fixed part is 47 bytes; the salt, the canary and the identity list follow.
The record is plaintext and leans on no key, so `tempest.Open` can read it
before it has derived anything. `ReadHeader` reports `found = false` for a
database that has not been created yet, `CreateHeader` refuses a second
bootstrap with `ErrAlreadyInitialized`, and a malformed record fails with
`ErrCorruptHeader` rather than being guessed at.

`Header` carries:

- `Secret`, a random 32-byte value generated per database. It is public and is
  the baseline every derivation starts from.
- `Password`, `Salt` and the three KDF costs. They are present only when the
  store has a password, and they are public because the KEK cannot exist
  without them.
- `Canary`, sealed with the store seed. Opening it proves the supplied password
  (or its absence) derives the expected seed.
- `PreviousIdentities`, the ledger identities used before past password
  changes, so events signed earlier stay verifiable.

A password is optional. With one, Argon2id stretches it and the result is mixed
into the seed, so the seed is not derivable from the file. Without one the seed
derives from the public secret alone, which is obfuscation rather than
confidentiality: anyone holding the file can derive the keys. `Header.Validate`
still requires a salt and sane costs whenever `Password` is set.

## Key derivation

```text
optional password ──Argon2id(salt, time, memory, threads)──▶ password key
secret(32) ──HKDF-SHA256(secret, salt = password key)──▶ store seed(32)

store seed ── system.DeriveFromSeed
   ├── SLIP-0021 tempest/<store>/v1 ──▶ per-store AEAD key
   └── SLIP-10  m/0'                ──▶ the ledger identity
```

`DeriveStoreSeed` is the only place the two inputs meet: it validates that the
secret is exactly `KeySize` bytes and, when a password is set, that the stored
salt and costs are usable, then derives the seed. `DeriveFromSeed` gives the
`Keys` value the root hands to each sub-store; `Keys.Wipe` overwrites the
material once the sub-stores have copied it.

The deterministic AES-SIV domain binds the store and the sub-domain:
`tempest/<store>/siv/<domain>/v1`.

```go
seed, err := system.DeriveStoreSeed(header.Secret[:], password, header.Salt,
	header.KDFTime, header.KDFMemory, header.KDFThreads)
if err != nil {
	return err
}
if err := system.VerifyStoreCanary(seed, header.Password, header.Canary); err != nil {
	return fmt.Errorf("wrong password: %w", err)
}
keys, err := system.DeriveFromSeed(seed)
if err != nil {
	return err
}
defer keys.Wipe()
```

`KDFKey` performs the Argon2id step alone, and `NewSalt`/`NewSecret` generate
the public parameters for a new store.

## Rotation checkpoint

A password change re-derives the store seed, which changes every per-store key.
Rewriting the sub-stores cannot be atomic across all of them, so the checkpoint
is written first:

```go
err := system.WritePendingRotation(bdb, system.PendingRotation{Header: next},
	oldSeed, newSeed)
```

`PendingRotation` holds the header to commit once every store is re-keyed plus
both seeds, each sealed under the other seed's canary key. That is what lets a
reopened store finish the re-key with either the old or the new password:
`ReadPendingRotation` reports the checkpoint, the caller re-keys the stores it
has not rewritten yet, commits the header and calls `DeletePendingRotation`.
An interrupted rotation therefore reports `ErrRotationIncomplete` instead of
leaving a store that neither password opens.

## Flags

`Encrypt*` bits select what is encrypted. `EncryptAll` is the zero value and
means every component, `EncryptNone` is the maximum `uint16` and means none, and
any other value selects the components whose bits are set. The same shape
applies to the ledger: `LedgerAll` is zero, `LedgerNone` is the maximum. New
flags are always appended, so the existing bit assignments stay stable.

- `ValidEncryption`/`ValidLedger` reject a selection with bits outside the
  defined vocabulary.
- `EncryptionMask`/`LedgerMask` resolve a selection to the concrete component
  bits, so a caller can test them with `HasFlag`.
- `EncryptionSelection`/`LedgerSelection` resolve a concrete mask back to the
  selection vocabulary, so an accessor can report what `Options` accepts.

## Errors

`ErrCorruptStore`, `ErrCorruptHeader`, `ErrInvalidPassword`, `ErrInvalidOptions`,
`ErrNotInitialized`, `ErrAlreadyInitialized` and `ErrRotationIncomplete` are
re-exported where the root needs them. KDF parameters are capped before
derivation (`MaxKDFTime`, `MaxKDFMemory`, `MaxKDFThreads`, with
`memory >= 8*threads`) so a tampered header cannot force an unbounded Argon2id
allocation.
