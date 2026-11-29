# ledger

Tamper-evident, append-only ledger log for tempest. Every mutating operation in
the `record`, `fstree`, `series` and `vector` stores can be recorded as a signed, hash-linked
event, so the trail proves *what* changed and *in which order* — and cannot be
forged, altered, reordered or spliced without the store's key material.

## Model

```text
store write ──commit──▶ ledger.Record(Entry)
                             │
                             ▼
              encode(Event) ──▶ ed25519.Sign(key, …) ──▶ events/<seq>
                             │                              │
                    PrevHash = SHA-256(encode(prev)) ───────┘
```

- **Authenticity.** Each event names the account, its Ed25519 identity and the
  schema, and is signed with that account identity. An event cannot be forged or
  silently altered without the key.
- **Interior integrity.** Every event carries `PrevHash`, the SHA-256 of the
  previous encoded event. Deleting, reordering or inserting an interior event
  breaks a hash and fails verification.
- **Start anchoring.** The first event links to a fixed genesis hash,
  `SHA-256("tempest/ledger/v1/genesis")`, so the beginning of the chain is fixed.

The trail lives in a top-level `ledger/` bucket (`bucket.LEDGER`) in the same
bbolt file as the stores, so it travels with snapshots and backups
automatically.

## Quick start

Ledger is enabled per open with `tempest.Options.Ledger`, mirroring the
encryption flags:

```go
store, err := tempest.Open(ctx, "app.db", 0o600, &tempest.Options{
	Password: "correct horse battery staple",
	Ledger:    tempest.LedgerAll, // or LedgerRecord | LedgerSeries, …
})
if err != nil {
	log.Fatal(err)
}

// … perform writes through the sub-stores …

res, err := store.VerifyLedger()
if err != nil {
	log.Fatal(err) // forged signature, broken link, or no trail
}
log.Printf("ledger: %d events, tip %x", res.Count, res.Tip)
```

| Flag | Records |
|------|---------|
| `LedgerNone` | nothing (set `Options.NoLedger`) |
| `LedgerRecord` | `record` writes |
| `LedgerFSTree` | `fstree` writes |
| `LedgerSeries` | `series` writes |
| `LedgerVector` | `vector` writes |
| `LedgerGraphs` | `graphs` writes |
| `LedgerObject` | `object` writes |
| `LedgerSearch` | `search` writes |
| `LedgerAll` | every store |

Unlike encryption flags, ledger flags are **not persisted**: they are a per-open
runtime choice. Opening with a flag set records events; opening without it
simply stops recording. There is no "open in the wrong mode" hazard, so the
flags stay out of the on-disk metadata and the format is unchanged.

## Anchoring the tip

The trail detects interior tampering but **cannot by itself detect tail
truncation**: deleting the last N events leaves a self-consistent prefix. To
detect that, record the chain tip somewhere the store's writer cannot reach —
a log, a separate database, a ledger:

```go
count, tip, err := store.Ledger().Head()
// persist (count, tip) out of band on a schedule
```

Later, compare the anchored tip against `VerifyLedger`'s `Result.Tip`. A tip that
is no longer a prefix of the current chain means events were removed from the
end. A scheduler that calls `Head` every few minutes and writes the pair to an
append-only log outside the store is enough; there is no helper in tempest
because the destination is the operator's choice.

## Using the package directly

The `ledger` package works on any `*bolt.DB`, so a store opened without the root
package can use it too:

```go
_, identity, err := ledger.DeriveKey(seed, "m/0'") // seed = 32-byte Argon2id output
rec, err := ledger.NewRecorder(bdb, identity, "owner", "default")

err = rec.Record(ledger.Entry{
	Store:  ledger.StoreRecord,
	Op:     "save",
	Entity: "users:u1",
	Digest: sha256sum(payload),
})

// The authorizer decides whether the event's identity may write its schema.
res, err := ledger.Verify(bdb, func(identity ed25519.PublicKey, schema string) bool {
	return true // replace with the grant check
})
```

`Record` opens its own short write transaction: it reads the head, computes the
next sequence number and `PrevHash`, encodes, signs, stores the event and
updates the head. bbolt serializes writers, so the sequence stays correct under
concurrent store writes. `Record` must be called **after** the store's write
has committed, never inside a store transaction.

## Identity and authorization

Events are signed with the authenticated account's identity key, derived from
the password at the SLIP-0010 hardened path `m/0'`. The password never touches
the ledger: `system.Authenticate` unwraps the master and the session hands the
identity key to the recorder.

Each event carries the account name, the signing identity and the schema.
`Verify` first asks an `Authorizer` whether that identity may write the event's
schema (the root builds it from the verified grant records, including the
identities an account used before a password change), then checks the signature
against the identity the event names. A revoked write grant therefore makes the
trail unverifiable for that identity, and a signature from another key fails
even when it is authorized.

## What is recorded

| Store | Operations |
|-------|------------|
| record (`record`) | `save`, `update`, `update_field`, `delete_struct`, `drop`, `set`, `set_bytes`, `delete` |
| file (`fstree`) | `mkdir`, `write`, `truncate`, `remove`, `remove_all`, `rename`, `copy`, `chmod`, `chtimes`, `chown`, `symlink`, `delete_fs` |
| series (`series`) | `insert`, `insert_many`, `delete_range`, `set_labels`, `set_retention`, `delete_series` |
| vector (`vector`) | `create_collection`, `upsert`, `delete`, `drop_collection` |
| search (`search`) | `create_index`, `upsert`, `delete`, `drop_index` |
| graphs (`graphs`) | `upsert`, `delete`, `drop` |
| object (`object`) | `put`, `delete`, `move`, `drop_bucket` |

Each event carries a SHA-256 `Digest` of the written payload (nil for deletes),
so re-hashing current data against the recorded digest detects content changes.

## Event encoding

An event is encoded with the package's own deterministic JSON encoder
(`canonicalBytes`): keys sorted at every depth and no insignificant whitespace.
**Those exact bytes are what is signed and stored** (with the Ed25519
signature appended). The hash chain is SHA-256 over the same bytes, so verifiers
do not need a canonicalisation step and a future event field holding a map still
has one signature per logical value. `TestEventEncodingIsCanonical` pins the stored
bytes to the canonical form.

`record.Set` records `set` and `record.SetBytes` records `set_bytes`: both write the same
encoded value, but the operation name preserves the caller's intent. Higher-level
packages are ledgerd at the layer that performs the write: `backup` writes
through the object store, so its writes appear as `object` events; the `store`
manager only opens stores and records nothing itself.

**Not recorded:** reads (`Get`, `Find`, `Range`, `Search`, `Stat`, `ReadFile`,
…), key/material lifecycle operations (`ReEncrypt`, `RotateAll`, `VerifyAll`,
`EnforceRetention`, `Flush`) and higher-level copy paths beyond the single
`copy` event. Re-hashing current records and comparing them to the recorded
digests (`VerifyData`) is out of scope for v1; the digest is present for a
future tool.

Ledger flags are a per-open runtime choice and are **not persisted**. If they
must survive a restart, the application has to open the store with the same
flags; changing that would require a metadata version bump and a canary
binding.

## Threat model

Guarantees, for a verifier holding the correct password:

- Every event is signed — no forging, no altering an existing event.
- The hash chain — no deleting, reordering or splicing interior events.
- The genesis anchor — the chain start is fixed.

Not guaranteed (by design, not by omission):

- **Tail truncation.** Delete the last N events and the prefix still verifies.
  Mitigation: anchor the tip out of band (see [Anchoring the tip](#anchoring-the-tip)).
- **Non-repudiation against the password holder.** The keys derive from the
  password, so anyone holding it can produce valid events. The trail proves
  integrity *against an attacker without the key*, the same trust boundary as
  the encryption itself.
- **Per-user identity.** Events record what happened, not which human did it.
- **Crash-atomic coupling.** An event is appended in its own transaction after
  the data write commits. A crash in between loses the *trailing* ledger event
  (the data is present, the event is not) — the same model as `record.ChangeHook`.

## Query, retention and export

`ledger.QueryEvents` filters retained events by store, op, entity, and a time
range. `Recorder.Export` writes retained events as newline-delimited JSON.
`Recorder.Prune` drops the contiguous prefix older than a cutoff and writes an
anchor (sequence + hash) so `Verify` starts from the retained tail instead of
genesis; the anchor is what keeps a pruned log verifiable. `ApplyRetention`
combines a maximum age and a maximum event count.

```go
events, err := ledger.QueryEvents(ctx, bdb, ledger.EventFilter{Entity: "memory:42"}, 100)
n, err := rec.ApplyRetention(ctx, time.Now(), ledger.Retention{MaxAge: 30 * 24 * time.Hour})
count, err := rec.Export(ctx, w, 0)
```

An anchor that predates the prune still covers the whole chain; keep the tip
alongside the anchor when you need an external witness. Pruning never advances
the head, so new events continue from the retained tail.

## Verification

`ledger.Verify` replays every event in sequence and returns the count and tip
hash. It fails on the first forged signature, broken link, or non-monotonic
sequence, and returns `ledger.ErrNoLog` when no trail exists. At the root,
`Store.VerifyLedger()` does the same using the public keys derived at open.
