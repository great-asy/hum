import { sha256 } from './sha256';

// Company sign-in (OIDC, #266). humd is the only OIDC client: the browser goes
// to GET /auth/oidc/start, the issuer, humd's callback, and back to
// /signin/done#hum_exchange=<code>; the page then trades the code and a
// verifier only this tab knows for a person key (POST /auth/oidc/exchange).
// The key never appears in a URL.

export const VERIFIER_KEY = 'hum.oidc.verifier';
export const NEXT_KEY = 'hum.oidc.next';
export const DONE_PATH = '/signin/done';

export interface OidcConfig {
  enabled: boolean;
  issuer: string | null;
}

function b64url(bytes: Uint8Array): string {
  let s = '';
  for (const b of bytes) s += String.fromCharCode(b);
  return btoa(s).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
}

/** 43 characters of [A-Za-z0-9_-] from 32 random bytes. */
export function newVerifier(): string {
  const b = new Uint8Array(32);
  crypto.getRandomValues(b);
  return b64url(b);
}

/**
 * base64url(sha256(verifier)), no padding (RFC 7636 S256). WebCrypto's digest
 * exists only in secure contexts; a humd served over plain http on a LAN
 * address has none, so fall back to the bundled SHA-256.
 */
export async function challengeOf(verifier: string): Promise<string> {
  const bytes = new TextEncoder().encode(verifier);
  if (globalThis.crypto?.subtle) return b64url(new Uint8Array(await crypto.subtle.digest('SHA-256', bytes)));
  return b64url(sha256(bytes));
}

export function startUrl(challenge: string): string {
  return `/api/v1/auth/oidc/start?return_to=${encodeURIComponent(DONE_PATH)}&exchange_challenge=${encodeURIComponent(challenge)}`;
}

/** The exchange code from `#hum_exchange=…`, or null. */
export function exchangeCode(hash: string): string | null {
  const m = /(?:^#|&)hum_exchange=([^&]+)/.exec(hash);
  if (!m) return null;
  const v = decodeURIComponent(m[1]!);
  return /^hx_[A-Za-z0-9_-]{43}$/.test(v) ? v : null;
}

/** Where to go after sign-in: only a path on this site, never sign-in itself. */
export function safeNext(next: string | null | undefined): string {
  if (!next || !next.startsWith('/') || next.startsWith('//') || next.startsWith('/\\') || next.startsWith('/signin')) return '/';
  return next;
}

/** The issuer's host for the button's small print. */
export function issuerHost(issuer: string | null): string | null {
  if (!issuer) return null;
  try {
    return new URL(issuer).host;
  } catch {
    return null;
  }
}
