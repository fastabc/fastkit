// Package encrypted wraps any objstore.Store to transparently encrypt and
// authenticate Object.Data at rest using versioned AES-256-GCM envelopes
// backed by cryptox.KeyRing.
//
// Encryption is scoped to an explicit Kind allowlist. Each envelope binds
// policy.Scope, key.Scope, key.Kind, key.Name, and keyID into AEAD AAD to
// prevent cross-scope or cross-key ciphertext substitution. ListMeta delegates
// to the underlying store without decrypting payloads.
package encrypted
