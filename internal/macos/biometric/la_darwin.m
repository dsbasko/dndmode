//go:build darwin
// +build darwin

#import <Foundation/Foundation.h>
#import <LocalAuthentication/LocalAuthentication.h>

// The LocalAuthentication bridge behind internal/macos/biometric.
//
// Deliberately thin: it creates, evaluates, invalidates and frees one
// LAContext, and nothing else. Every decision — when to re-arm, how long to
// wait, what an error code means, whether to signal the session — lives in
// session.go, where it is unit-tested without a sensor. There is no
// _cgo_export.h here and no call back into Go: the verdict of an evaluation
// travels back as the return value of a blocking call made from a goroutine.
//
// There is no global state either. One LAContext per evaluation, owned by the
// Go side as an opaque pointer, so cancelling a session means invalidating
// exactly the context it is blocked on. The Go side also serialises free
// against invalidate (Session.mu): this file assumes, and does not check, that
// a context is never used after biometric_context_free.

// Returned when LocalAuthentication answered without an NSError — documented
// as impossible, handled so a nil error can never read as success (0). LAError
// codes are all small negatives, so this cannot collide with one.
#define BIOMETRIC_NO_ERROR_CODE (-99999)

// biometric_context_new returns a retained LAContext as an opaque pointer.
//
// The empty fallback title removes the "Use Password..." button. The policy
// below is biometrics-only and the account password must never become a way
// past the shield; the keyboard is swallowed by the tap anyway, so the button
// could not be used — removing it keeps the prompt honest about that.
void *biometric_context_new(void) {
    LAContext *ctx = [LAContext new];
    ctx.localizedFallbackTitle = @"";
    return (void *)CFBridgingRetain(ctx);
}

// biometric_context_free balances biometric_context_new.
void biometric_context_free(void *p) {
    if (p == NULL) {
        return;
    }
    CFBridgingRelease(p);
}

// biometric_can_evaluate returns 0 when Touch ID can be evaluated right now,
// otherwise the LAError code explaining why not: no sensor, lid closed without
// a Touch ID keyboard, no enrolled finger, lockout after too many failed
// matches. Never shows UI.
long biometric_can_evaluate(void *p) {
    @autoreleasepool {
        LAContext *ctx = (__bridge LAContext *)p;
        NSError *err = nil;
        if ([ctx canEvaluatePolicy:LAPolicyDeviceOwnerAuthenticationWithBiometrics error:&err]) {
            return 0;
        }
        return (err != nil && [err.domain isEqualToString:LAErrorDomain] && err.code != 0)
            ? (long)err.code : BIOMETRIC_NO_ERROR_CODE;
    }
}

// biometric_evaluate blocks the calling thread until the evaluation ends and
// returns 0 on a matched fingerprint, otherwise the LAError code. The reply
// block runs on a LocalAuthentication-private queue, never on the caller's
// thread, so waiting on a semaphore here cannot deadlock: the caller is a plain
// goroutine, not the main thread.
//
// LAPolicyDeviceOwnerAuthenticationWithBiometrics, NOT
// LAPolicyDeviceOwnerAuthentication: the latter also accepts the account
// password and a paired Apple Watch, i.e. unlock paths nobody configured,
// typed into a prompt the shield hides.
long biometric_evaluate(void *p) {
    @autoreleasepool {
        LAContext *ctx = (__bridge LAContext *)p;
        __block long rc = BIOMETRIC_NO_ERROR_CODE;
        dispatch_semaphore_t done = dispatch_semaphore_create(0);
        [ctx evaluatePolicy:LAPolicyDeviceOwnerAuthenticationWithBiometrics
            localizedReason:@"remove the dndmode shield"
                      reply:^(BOOL ok, NSError *err) {
            // 0 means "lower the shield", so it comes from ok == YES and
            // from nothing else: a NO carrying a nil error, a zero code or an
            // error from another domain (whose numbers mean nothing here) is
            // a failure with no usable reason.
            if (ok) {
                rc = 0;
            } else if (err != nil && [err.domain isEqualToString:LAErrorDomain] && err.code != 0) {
                rc = (long)err.code;
            } else {
                rc = BIOMETRIC_NO_ERROR_CODE;
            }
            dispatch_semaphore_signal(done);
        }];
        dispatch_semaphore_wait(done, DISPATCH_TIME_FOREVER);
        return rc;
    }
}

// biometric_invalidate cancels an in-flight evaluation — its reply fires with
// LAErrorAppCancel, which unblocks biometric_evaluate and takes the hidden
// system prompt down with it — and makes the context refuse any later one
// (LAErrorInvalidContext). Safe from any thread, including while
// biometric_evaluate is blocked on the same context.
void biometric_invalidate(void *p) {
    LAContext *ctx = (__bridge LAContext *)p;
    [ctx invalidate];
}
