# Implementation plan — TPM ("Platform") as an additional store-seed factor

This document is a complete, executable plan. It is written for a coding agent
(e.g. Reasonix + deepseek-flash) to implement phase by phase, each phase landing
as one or a few reviewable commits.

## Progress

| Step | State |
|------|-------|
| 0. bip39 import fix + `go-tpm` dependency | done |
| 1. Seed derivation (platform factor, mode-bound salt) | done |
| 2. Header fields, validation and framing | done (landed with step 1: the canary needs the flag) |
| 3. `internal/tpm` (Seal/Unseal/Available) | done (end-to-end test is device-gated, see §12) |
| 4. Public API (`Options.Platform`, `ErrPlatformUnavailable`) | done |
| 5. Enable-platform and bootstrap (one-time mnemonic) | done for creation; `Store.EnablePlatform` lands with step 6 (enabling on an existing store is a re-key) |
| 6. Rotation across the four modes | done (`EnablePlatform` landed here too) |
| 7. Recovery and re-sealing | done |
| 8. Tests | done (hermetic, through the TPM seam) |
| 9. Docs | pending |
| 10. Single-version cleanup | pending |

## Goal

Add the **local platform TPM** as a third factor in a tempest store's seed
derivation. Today a store's seed derives from the unencrypted header **secret**
alone, or from **secret + an Argon2id password key**. This plan adds a
**platform secret** (a 32-byte value sealed to the local TPM) so the seed can
also depend on it, giving exactly these four modes:

| Mode | Factors | Seed inputs |
|------|---------|-------------|
| 1. Header | secret | `secret` |
| 2. Header + Password | secret + password key | `secret`, `passwordKey` |
| 3. Header + Platform | secret + platform secret | `secret`, `platformSecret` |
| 4. Header + Platform + Password | secret + platform secret + password key | `secret`, `platformSecret`, `passwordKey` |

The platform secret is generated on enabling "platform mode", **converted to a
BIP39 mnemonic and displayed once** (the recovery phrase), and **sealed to the
TPM**. The recovery phrase is the only future substitute for the TPM key: if the
TPM is unavailable, the caller supplies the phrase to open the store.

## Resolved design decisions (confirmed with the user)

- **PCR binding:** configurable via `Options.Platform.PCRs`; an empty list means
  no PCR policy (any boot can unseal). Opt-in PCR binding for tamper-evidence.
- **Recovery path:** an explicit `Options.Platform.Recovery` (the mnemonic) or
  `Options.Platform.RecoverySecret` (the 32-byte secret) bypasses the TPM at
  open; a separate `Store.ReSealPlatform()` re-seals the secret to the (new) TPM.
- **TPM client & tests:** add `github.com/google/go-tpm` (userspace `tpm2`) as a
  module dependency; tests run against the in-process TPM simulator, no hardware
  required in CI.
- **BIP39:** use the vendored `internal/crypto/bip39` package (already in-tree),
  which maps entropy ↔ mnemonic directly. The 32-byte (256-bit) platform secret
  maps to a 24-word mnemonic with no BIP39 passphrase: the mnemonic **is** the
  entropy, so entering the phrase recovers the exact platform secret.

---

## Contents

1. [Key hierarchy and seed derivation](#1-key-hierarchy-and-seed-derivation)
2. [Header changes (on-disk)](#2-header-changes-on-disk)
3. [New `internal/tpm` package (userspace client)](#3-new-internaltpm-package-userspace-client)
4. [BIP39 recovery phrase (`internal/crypto/bip39`)](#4-bip39-recovery-phrase-internalcryptobip39)
5. [Public API surface](#5-public-api-surface)
6. [Enable-platform and bootstrap flow](#6-enable-platform-and-bootstrap-flow)
7. [Rotation across the four modes](#7-rotation-across-the-four-modes)
8. [Recovery and re-sealing](#8-recovery-and-re-sealing)
9. [Privileges and device access](#9-privileges-and-device-access)
10. [Security invariants and threat model](#10-security-invariants-and-threat-model)
11. [Files touched](#11-files-touched)
12. [Tests](#12-tests)
13. [Verification](#13-verification)
14. [Risks and open items](#14-risks-and-open-items)

---

## 1. Key hierarchy and seed derivation

`store/system/header.go` currently does:

```go
seed = HKDF-SHA256(secret, salt = passwordKey, info = "tempest/store/seed/v1")
```

where `passwordKey` is the 32-byte Argon2id output (or nil). Extend this with a
third input, the 32-byte **platform secret**, and make the HKDF salt a canonical,
unambiguous combination of the two optional factors:

```go
func DeriveStoreSeed(secret []byte, password string, salt []byte,
    time, memory uint32, threads uint8, platform []byte) ([]byte, error)
```

```go
// buildSeedSalt returns the HKDF salt. It is a one-byte mode tag followed by
// each present 32-byte factor, so every factor combination derives a distinct
// seed and the order is never ambiguous.
func buildSeedSalt(passwordKey, platform []byte) []byte {
    mode := byte(0)
    salt := make([]byte, 0, 1+KeySize+KeySize)
    if len(passwordKey) == KeySize {
        mode |= 0x01
        salt = append(salt, passwordKey...)
    }
    if len(platform) == KeySize {
        mode |= 0x02
        salt = append(salt, platform...)
    }
    return append([]byte{mode}, salt...)
}
```

Rules (unchanged where they already hold):

- `passwordKey = KDFKey(password, salt, time, memory, threads)` when a password
  is set; nil otherwise.
- `platform` is nil in modes 1 and 2, and the 32-byte platform secret in modes 3
  and 4. A 0-length or wrong-length platform input is `ErrInvalidKey`.
- The seed feeds `system.DeriveFromSeed` unchanged, so per-store keys and the
  ledger identity (`m/0'`) change only when the seed changes.

### Mode flags and canary binding

`store/system/system.go` / `header.go`:

```go
const (
    headerFlagPassword = byte(1 << 0) // existing
    headerFlagPlatform = byte(1 << 1) // new
)

// CanaryPlaintext binds the canary to the factor combination.
func CanaryPlaintext(password, platform bool) string {
    var flag byte
    if password { flag |= headerFlagPassword }
    if platform { flag |= headerFlagPlatform }
    return fmt.Sprintf("%s/0x%02x", canaryPlaintextPrefix, flag)
}

func SealStoreCanary(seed []byte, password, platform bool) ([]byte, error)
func VerifyStoreCanary(seed []byte, password, platform bool, sealed []byte) error
```

A wrong factor combination now fails the canary, so opening a platform store
without the platform secret (or with a wrong one) is `ErrInvalidPassword`, and
vice versa.

---

## 2. Header changes (on-disk)

File: `store/system/header.go`.

### 2.1 `Header` struct

```go
type Header struct {
    Secret [KeySize]byte `json:"secret"`

    Password bool   `json:"password,omitempty"`
    Salt     []byte `json:"salt,omitempty"`
    KDFTime    uint32 `json:"kdf_time,omitempty"`
    KDFMemory  uint32 `json:"kdf_memory,omitempty"`
    KDFThreads uint8  `json:"kdf_threads,omitempty"`

    // NEW
    Platform       bool   `json:"platform,omitempty"`
    PlatformSealed []byte `json:"platform_sealed,omitempty"` // TPM sealed blob
    PlatformPCRs   []int  `json:"platform_pcrs,omitempty"`   // PCR binding (empty = none)

    Canary            []byte   `json:"canary,omitempty"`
    PreviousIdentities [][]byte `json:"previous_identities,omitempty"`
}
```

### 2.2 Validation

Extend `Header.Validate`:

- `Platform == false` requires `len(PlatformSealed) == 0` and `len(PlatformPCRs) == 0`.
- `Platform == true` requires `len(PlatformSealed) > 0` (a sealed blob to unseal
  at open).
- Every PCR index must be a valid TPM PCR (`0 <= p < 24`, or the platform's
  reported PCR count — validate in the `internal/tpm` layer too).
- The existing password/secret/canary/identity checks stay.

### 2.3 Binary framing

`encodeHeader`/`decodeHeader` currently frame
`magic(4) | version(1) | flags(1) | secret(32) | saltlen(1) | salt | time(4) |
memory(4) | threads(1) | canarylen(2) | canary | idcount(2) | ids`.

Append two fields after `threads` and before the canary length, so the layout
stays additive and the existing decode offsets are preserved:

```text
… threads(1) |
platform_pcrs_count(1) | platform_pcrs(int8 each) |
platform_sealed_len(2) | platform_sealed |
canarylen(2) | canary | idcount(2) | ids
```

- Bump `headerVersion` is **not** required (pre-release, single v1), but keep the
  `headerVersion == 1` acceptance. The `flags` byte now carries
  `headerFlagPassword | headerFlagPlatform`; update the unknown-flags check to
  `raw[5] &^ (headerFlagPassword|headerFlagPlatform)`.
- `Validate` is re-checked after decode (it already is), so a platform header
  without a sealed blob is refused.

---

## 3. New `internal/tpm` package (userspace client)

New package `internal/tpm` (module-private). It is the only place that talks to
`github.com/google/go-tpm`.

### 3.1 Surface

```go
package tpm

// Seal seals secret to the TPM under the storage primary key (SRK) and returns
// the sealed blob to store off-TPM. pcrs is an optional PCR selection; an empty
// selection seals with no policy.
func Seal(device string, secret []byte, pcrs []int) ([]byte, error)

// Unseal opens a sealed blob produced by Seal and returns the original secret.
func Unseal(device string, sealed []byte) ([]byte, error)

// Available reports whether a TPM is reachable at device without sealing or
// unsealing anything.
func Available(device string) bool
```

### 3.2 Implementation sketch (go-tpm, `tpm2/transport`)

- `tpm2.OpenTPM(device)` (default `device == ""` → `/dev/tpmrm0`, fallback
  `/dev/tpm0`) returns a `transport.TPMCloser`.
- `Seal`:
  1. `tpm2.CreatePrimary` with hierarchy `tpm2.TPMRHOwner` and the standard SRK
     template (`tpm2.SRKTemplateECC()` or `tpm2.SRKTemplateRSA()`).
  2. Build the auth policy: empty for `len(pcrs)==0`; otherwise a
     `tpm2.PCRSelection` over `pcrs` and a trial/policy session producing the
     policy digest (`tpm2.PolicyPCR` digest).
  3. `tpm2.Seal(parent, parentPassword, secret, authPolicy)` →
     `SealResponse{OutPrivate, OutPublic}`.
  4. Store `OutPrivate` (the blob). `OutPublic` is optional metadata; it can be
     discarded because `Unseal` re-loads under a freshly created SRK.
  5. `tpm2.FlushContext` the transient SRK handle.
- `Unseal`:
  1. `CreatePrimary` (SRK) again.
  2. `tpm2.Load(parent, parentPassword, OutPublic, OutPrivate)` → loaded handle.
  3. `tpm2.Unseal(handle, parentPassword)` → the secret.
  4. Flush the transient handles.
- `Available`: `OpenTPM` + `tpm2.GetCapability` (or a cheap `ReadPClock`/`GetRandom`)
  inside a short timeout; return false on `os.IsNotExist`/permission errors.

The blob (`OutPrivate`) is opaque and device-specific in practice (it is bound to
the SRK's primary seed of that TPM), which is exactly why the **recovery
mnemonic** is the substitute when the TPM changes or is lost.

### 3.3 Device discovery and no-elevated-privileges goal

- Prefer `/dev/tpmrm0` (kernel resource manager): it virtualises the single
  hardware TPM for multiple users and is the least-privilege path.
- Fall back to `/dev/tpm0` when the resource manager is absent.
- `Options.Platform.Device` overrides the default.
- Document (README + CRYPTO.md) that TPM device access is OS policy: on Linux the
  device node is typically `tss` group or a udev rule; membership grants access
  without root. The store never requires root: it uses the pure-Go userspace
  transport and fails cleanly (`ErrPlatformUnavailable`) when the device is not
  accessible, at which point the recovery mnemonic is the path.

---

## 4. BIP39 recovery phrase (`internal/crypto/bip39`)

The vendored package already provides the needed API. Use only the direct
entropy↔mnemonic mapping:

```go
// generate (32-byte platform secret → 24-word mnemonic)
mnemonic, err := bip39.NewMnemonic(platformSecret)       // 256 bits → 24 words

// recover (24-word mnemonic → 32-byte platform secret)
platformSecret, err := bip39.EntropyFromMnemonic(mnemonic) // validates checksum
```

- `bip39.EntropyFromMnemonic` validates the word count and checksum, returning
  `bip39.ErrInvalidMnemonic`/`bip39.ErrChecksumIncorrect` for a bad phrase.
- Do **not** use `bip39.NewSeed`/`NewSeedWithErrorChecking`: those derive a BIP32
  seed via PBKDF2 and are the wrong shape — the recovery phrase must map straight
  back to the exact 32-byte platform secret.
- Pre-requisite to verify: `internal/crypto/bip39/bip39.go` currently imports
  `github.com/malivvan/crypto/pbkdf2`, which is not a module dependency. Since
  only `NewMnemonic`/`EntropyFromMnemonic` are needed, either drop the unused
  `pbkdf2` import or repoint it to `golang.org/x/crypto/pbkdf2` (already a
  dependency). Commit this fix first.

---

## 5. Public API surface

File: `tempest.go` (root package) + `store/system`.

### 5.1 `Options.Platform`

```go
// PlatformOptions enables the TPM as a seed factor and configures how it is
// sealed and how it is recovered.
type PlatformOptions struct {
    // Enabled requires the platform secret for the store seed.
    Enabled bool

    // Device is the TPM device path. Empty selects /dev/tpmrm0 with a
    // /dev/tpm0 fallback.
    Device string

    // PCRs binds the sealed secret to these PCRs. Empty seals with no policy.
    PCRs []int

    // Recovery is the BIP39 recovery phrase, used instead of the TPM when it
    // is unavailable. Mutually exclusive with RecoverySecret.
    Recovery string

    // RecoverySecret is the raw 32-byte platform secret, used instead of the
    // TPM when it is unavailable.
    RecoverySecret []byte

    // Mnemonic, when non-nil, is called exactly once with the recovery phrase
    // the moment a new platform secret is generated (enable platform). If it
    // is nil, the mnemonic is returned by the operation that generated it.
    Mnemonic func(string) error
}
```

The four modes resolve from the existing `Options.Password` and the new
`Options.Platform`:

| `Password != ""` | `Platform.Enabled` | Mode |
|---|---|---|
| false | false | Header |
| true  | false | Header + Password |
| false | true  | Header + Platform |
| true  | true  | Header + Platform + Password |

### 5.2 Opening

`tempest.Open(ctx, path, mode, options)`:

- Reads the header; derives the seed with `DeriveStoreSeed(secret, password,
  salt, kdf, platformSecret)` where `platformSecret` is obtained by:
  1. `tpm.Unseal(device, header.PlatformSealed)` when `Platform.Enabled` and no
     recovery input is supplied; or
  2. `bip39.EntropyFromMnemonic(options.Platform.Recovery)`, or
     `options.Platform.RecoverySecret`, when the caller supplies recovery; or
  3. nil in modes 1/2.
- Verifies the canary with `VerifyStoreCanary(seed, header.Password,
  header.Platform, header.Canary)`.
- If the header requires platform and the TPM unseal fails (or no recovery is
  supplied), return `ErrPlatformUnavailable` (a new sentinel) rather than
  `ErrInvalidPassword`, so the caller knows to supply the recovery phrase.

New sentinels:

```go
// tempest
var ErrPlatformUnavailable = errors.New("tempest: platform (TPM) unavailable; supply the recovery phrase")
```

### 5.3 Reporting

`Store.Meta()` already returns header facts; extend it (or add `Store.HeaderMode()`)
to report the active factor mode: `Password bool`, `Platform bool`.

---

## 6. Enable-platform and bootstrap flow

### 6.1 New database with platform (mode 3/4)

`Open` on an uninitialized database with `Options.Platform.Enabled`:

1. Generate the 32-byte platform secret (`crypto/rand`).
2. `mnemonic, _ := bip39.NewMnemonic(platformSecret)`.
3. Invoke `options.Platform.Mnemonic(mnemonic)` if set; if nil, stash it so the
   caller gets it back (see §6.3).
4. `sealed, err := tpm.Seal(options.Platform.Device, platformSecret, options.Platform.PCRs)`.
5. Build the header with `Platform: true`, `PlatformSealed: sealed`,
   `PlatformPCRs: options.Platform.PCRs`, and the password fields when
   `Password != ""`.
6. Derive the seed, seal the mode-bound canary, write the header.

The platform secret is wiped immediately after sealing and mnemonic derivation;
it is never written in plaintext.

### 6.2 Enabling platform on an existing store

`Store.Rotate` (see §7) transitions an existing store into a platform mode:
generate the secret → mnemonic → seal → write the pending rotation → re-key.

### 6.3 Returning the mnemonic once

The mnemonic must be shown exactly once and then never recoverable from the
store. Two paths, both supported:

- `Options.Platform.Mnemonic func(string) error` callback, invoked synchronously
  at generation time; or
- `Store.EnablePlatform(ctx, EnablePlatformOptions) (mnemonic string, err error)`
  as an explicit standalone operation that returns the phrase, for callers that
  prefer a return value over a callback.

`EnablePlatform` is the recommended one-shot API; `Options.Platform.Mnemonic`
remains for the `Open`-with-creation path.

---

## 7. Rotation across the four modes

File: `store/system/rotation.go` + root `Store.Rotate`.

`Store.Rotate(ctx, RotateOptions)` grows from "add/change/remove password" to
"set the factor combination":

```go
type RotateOptions struct {
    CurrentPassword string
    NewPassword     string          // empty removes the password factor
    KDFTime, KDFMemory uint32
    KDFThreads      uint8
    Verify          bool

    // NEW
    Platform   *PlatformOptions // nil = leave platform unchanged; Enabled toggles it
    PlatformSecret []byte       // existing secret to re-seal under new PCRs/TPM
}
```

Semantics:

- Any change that alters the seed (add/remove/change password **or** platform
  secret) re-keys every encrypted sub-store through the existing pending-rotation
  checkpoint, exactly as password rotation does today.
- The pending record already carries the new `Header` plus old/new seeds sealed
  under the opposite canary keys; because the platform secret is inside the seed
  derivation, it needs no separate handling in the checkpoint — only the new
  header (with its `PlatformSealed`/`PlatformPCRs`) and the two seeds.
- `SealWithSeed`/`OpenWithSeed` are reused unchanged.
- The ledger identity rotates with the seed, and `PreviousIdentities` accumulates
  as today.

### Mode transitions

| From → To | What changes |
|---|---|
| Header → +Platform | generate + seal secret, produce mnemonic, re-key |
| Header → +Password | existing behavior |
| +Password → +Platform+Password | generate + seal secret, produce mnemonic, re-key |
| +Platform → Header | delete `PlatformSealed`/`PlatformPCRs`, re-key (seed changes) |
| +Platform → +Password+Platform | add password fields, re-key |
| platform re-seal only | same secret, new `PlatformSealed`/`PlatformPCRs`; **no** re-key (seed unchanged) |

---

## 8. Recovery and re-sealing

### 8.1 Recovery at open

When the TPM is unavailable, the caller supplies the recovery phrase:

```go
opts := &tempest.Options{
    Password:  "…",                 // if mode 4
    Platform:  &tempest.PlatformOptions{
        Enabled:  true,
        Recovery: "abandon ability … (24 words)",
    },
}
st, err := tempest.Open(ctx, path, 0o600, opts)
```

`Open` derives the platform secret via `bip39.EntropyFromMnemonic`, verifies the
canary, and proceeds without touching the TPM. `Recovery` and `RecoverySecret`
are mutually exclusive; supplying both is `ErrInvalidOptions`.

### 8.2 Re-sealing

```go
// ReSealPlatform re-seals the current platform secret to the TPM (optionally
// under new PCRs), replacing the stored sealed blob. It is the recovery path
// after a TPM change, clear, or PCR change. It does NOT change the seed.
func (s *Store) ReSealPlatform(ctx context.Context, opts ReSealPlatformOptions) error

type ReSealPlatformOptions struct {
    Device    string // "" = default
    PCRs      []int
    Secret    []byte // the recovered platform secret to re-seal
}
```

`ReSealPlatform` requires the caller to hold the platform secret (via the
recovery phrase entered at a prior open, or `Secret`), seals it, and rewrites the
header's `PlatformSealed`/`PlatformPCRs` in one transaction. The seed and all
sub-store keys are untouched.

---

## 9. Privileges and device access

"Userspace, no elevated privileges" is realized as:

- `github.com/google/go-tpm` is pure Go (no cgo) and talks to the kernel TPM
  device directly; no root and no daemon are required by the library.
- Default device `/dev/tpmrm0` (kernel resource manager), fallback `/dev/tpm0`.
- Access is OS policy, not library policy: on Linux the device node is owned by
  `root:tss` (or similar). The store documents that the caller needs read/write
  on the node (group membership or a udev rule) — never root — and fails with
  `ErrPlatformUnavailable` otherwise.
- The recovery mnemonic is the guaranteed escape hatch: a store is never bricked
  by a missing TPM.

Document this in `README.md` (quick start + encryption section) and `CRYPTO.md`
(platform factor + threat model).

---

## 10. Security invariants and threat model

- The platform secret is never persisted in plaintext: it exists only (a) sealed
  in the TPM blob, and (b) as the one-time BIP39 mnemonic shown to the user.
- The canary plaintext binds the full factor mode (password + platform flags), so
  a store opened with the wrong factor combination fails authentication.
- The recovery mnemonic is the full substitute for the TPM key: guarding it is
  the user's responsibility, and the docs must say so (it is *not* a lower-trust
  path, it is the same 256 bits).
- The platform secret is a possession factor (something the machine has / the
  user wrote down), the password is a knowledge factor (something the user
  knows); mode 4 is two-factor.
- Without PCR binding the TPM is a key-storage device; with PCR binding it adds
  measured-boot tamper evidence. The plan ships no-PCR by default and PCR binding
  opt-in.
- Add these to `CRYPTO.md`'s threat model; do not claim the TPM binds anything
  it does not (e.g. no PCR policy means the secret unseals on any boot).

---

## 11. Files touched

- `store/system/header.go` — header flags/fields, `DeriveStoreSeed`,
  `buildSeedSalt`, `CanaryPlaintext`, `SealStoreCanary`/`VerifyStoreCanary`,
  `encodeHeader`/`decodeHeader`, `Header.Validate`.
- `store/system/rotation.go` — pending rotation unchanged in shape; `RotateOptions`
  lives in the root package and drives it.
- `internal/tpm/` (new) — `Seal`, `Unseal`, `Available` over go-tpm.
- `internal/crypto/bip39/` (existing) — fix the `pbkdf2` import; otherwise used
  as-is.
- `tempest.go` — `Options.Platform`, `ErrPlatformUnavailable`, `Open` platform
  branch, `Rotate` platform transitions, `ReSealPlatform`, `EnablePlatform`,
  `Store.Meta`/`HeaderMode`.
- `go.mod`/`go.sum` — add `github.com/google/go-tpm` (and, if used, its simulator
  package) + the `internal/crypto/bip39` pbkdf2 fix.
- Docs — `README.md`, `CRYPTO.md`, `store/system/README.md`.

---

## 12. Tests

- **TPM (device or simulator):** `Seal`/`Unseal` round-trip, a tampered blob is
  refused, `Available` returns false for a bogus path.

  Implementation note: the simulator route needs `go-tpm-tools`, which builds
  the Microsoft reference TPM through **cgo and the OpenSSL headers**. That
  breaks the `CGO_ENABLED=0` matrix this repository gates on, so the end-to-end
  seal/unseal test is gated on a real device instead: it runs when
  `TEMPTEST_TPM_DEVICE` is set or `/dev/tpmrm0` / `/dev/tpm0` exists, and skips
  otherwise. Everything else in the package (blob codec, PCR bitmap, seal
  template, unavailability paths) is pure Go and always runs.
- **BIP39:** 256-bit entropy → 24 words → same entropy; checksum rejection on a
  tampered word; `ErrInvalidMnemonic` on a bad length.
- **Modes:** create and reopen each of the four modes against the simulator;
  opening a platform store with the wrong (or missing) platform secret fails
  `ErrInvalidPassword`/`ErrPlatformUnavailable`.
- **Recovery:** with the simulator "removed" (a nil/broken device), open a
  platform store using the recovery mnemonic and using `RecoverySecret`; assert
  the derived seed and keys are identical to the TPM path.
- **Re-seal:** `ReSealPlatform` under new PCRs keeps the seed/keys and updates the
  blob; a subsequent open unseals with the new PCRs.
- **Rotation:** every mode-transition table entry re-keys correctly and the
  pending checkpoint survives an interrupted rotate (reopen with old/new factors).
- **PCR binding:** a sealed blob under PCRs fails to unseal when the simulator
  PCR state differs (or is simply exercised end-to-end with a pinned PCR set).

---

## 13. Verification

```sh
test -z "$(gofmt -l .)"
go vet ./...
go build ./...
CGO_ENABLED=0 go build ./...
go test -count=1 -timeout 300s ./...
go test -race -count=1 -timeout 600s ./...
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
go mod tidy -diff
```

`CGO_ENABLED=0` and the 386/qemu compat matrix must stay green (go-tpm is pure
Go; confirm no cgo is pulled in).

---

## 14. Risks and open items

1. **TPM device access is OS policy.** "No elevated privileges" holds only when
   the user has access to `/dev/tpmrm0` (group/udev). The store cannot change
   OS permissions; the recovery mnemonic is the fallback, and the docs state it.
2. **The sealed blob is TPM-bound.** `OutPrivate` is bound to that TPM's SRK
   primary seed, so moving the blob to another machine does not work — that is
   intentional, and recovery is the mnemonic.
3. **The mnemonic is the full secret.** It must be treated as a 256-bit secret;
   the plan deliberately does not add a BIP39 passphrase (the phrase alone
   recovers everything). Flag if a passphrase is later required.
4. **PCR binding breaks on firmware/OS updates.** Opt-in and documented; the
   recovery mnemonic re-seals under the new PCR values.
5. **`internal/crypto/bip39` import.** Its `pbkdf2` import currently references a
   non-dependency (`github.com/malivvan/crypto/pbkdf2`); fix it as step 0 (drop
   or repoint to `golang.org/x/crypto/pbkdf2`).
6. **go-tpm version.** Pin a released `github.com/google/go-tpm` version; its
   `tpm2/transport` API is stable across recent releases, but the plan's
   `Seal`/`Unseal`/`CreatePrimary`/`Load` sketch should be confirmed against the
   pinned version's symbols.
