//go:build darwin

// Package biometric lowers the shield on a matched Touch ID fingerprint — a
// second unlock path next to the typed unlock code, never a replacement for it.
//
// # A second trigger, not a second Verifier
//
// The unlock code is matched by internal/matcher against the keystroke ring.
// Touch ID has nothing to do with keystrokes: LocalAuthentication answers
// "matched" or an error code, and the sensor is not a key the event tap ever
// sees. So this package does not implement matcher.Verifier and does not touch
// the poller. It runs its own evaluation loop and, on a match, does the same
// thing the poller does on a matched code: a non-blocking send on the
// session's exit trigger. From there the shutdown is identical.
//
// # The unlock code stays mandatory
//
// Touch ID can disappear in the middle of a session: the lid closes onto an
// external display, or a stranger tries five wrong fingers and macOS locks
// biometry out until the account password is entered. In both cases the typed
// code is the only way out, which is why enabling Touch ID changes nothing
// about the ErrEmptyUnlockCode rule — a config with no usable code still
// refuses to start.
//
// # Silent on a wrong finger
//
// The system Touch ID prompt is drawn below the shield (CGShieldingWindowLevel
// is above it), so a failed match shows nothing and makes no sound. This
// package keeps that property on its own side: it never logs a failed
// attempt, a retry or a count of either — the same rule as "nothing is logged
// per keystroke". Only the match itself (INFO) and availability transitions
// (DEBUG) are logged.
//
// # Policy
//
// LAPolicyDeviceOwnerAuthenticationWithBiometrics, with the fallback button
// blanked. The broader LAPolicyDeviceOwnerAuthentication would also accept the
// account password and a paired Apple Watch, i.e. unlock paths the user never
// configured. Any fingerprint enrolled for the macOS account matches; that is
// documented next to the touch_id config key.
//
// # Testability
//
// la_darwin.m is a five-function pass-through to LAContext. The loop that
// decides when to re-arm, how long to back off and when to stop lives in
// session.go behind the authContext interface, and is unit-tested with a fake
// context — no sensor, no TCC, no finger.
package biometric
