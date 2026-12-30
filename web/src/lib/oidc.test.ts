import { describe, expect, it } from 'vitest';
import { challengeOf, exchangeCode, issuerHost, newVerifier, safeNext, startUrl } from './oidc';

describe('oidc', () => {
  it('derives the S256 challenge of RFC 7636', async () => {
    expect(await challengeOf('dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk')).toBe('E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM');
  });
  it('derives the same challenge without WebCrypto (plain http)', async () => {
    const real = globalThis.crypto.subtle;
    Object.defineProperty(globalThis.crypto, 'subtle', { value: undefined, configurable: true });
    try {
      expect(await challengeOf('dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk')).toBe('E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM');
    } finally {
      Object.defineProperty(globalThis.crypto, 'subtle', { value: real, configurable: true });
    }
  });
  it('makes verifiers humd accepts', () => {
    expect(newVerifier()).toMatch(/^[A-Za-z0-9_-]{43}$/);
  });
  it('reads only a well-formed exchange code from the fragment', () => {
    const code = 'hx_' + 'a'.repeat(43);
    expect(exchangeCode(`#hum_exchange=${code}`)).toBe(code);
    expect(exchangeCode(`#x=1&hum_exchange=${code}`)).toBe(code);
    expect(exchangeCode('#hum_exchange=nope')).toBeNull();
    expect(exchangeCode('')).toBeNull();
  });
  it('keeps the next page on this site', () => {
    expect(safeNext('/drafts?for=me')).toBe('/drafts?for=me');
    expect(safeNext('//evil.example')).toBe('/');
    expect(safeNext('https://evil.example')).toBe('/');
    expect(safeNext('/signin')).toBe('/');
    expect(safeNext(null)).toBe('/');
  });
  it('builds the start URL and shows the issuer host', () => {
    expect(startUrl('abc')).toBe('/api/v1/auth/oidc/start?return_to=%2Fsignin%2Fdone&exchange_challenge=abc');
    expect(issuerHost('https://login.example.com/realms/x')).toBe('login.example.com');
    expect(issuerHost(null)).toBeNull();
  });
});
