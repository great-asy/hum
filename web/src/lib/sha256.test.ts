import { describe, expect, it } from 'vitest';
import { extractKey } from './auth';
import { buildQuery } from './api';
import { contentId, sha256, sha256Hex, shortHash, toHex } from './sha256';

describe('sha256', () => {
  it('matches known digests', async () => {
    expect(await sha256Hex(new Uint8Array())).toBe('e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855');
    expect(await sha256Hex(new TextEncoder().encode('abc'))).toBe('ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad');
  });
  it('gives the same digests in plain JS, for pages over plain http', async () => {
    expect(toHex(sha256(new Uint8Array()))).toBe('e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855');
    expect(toHex(sha256(new TextEncoder().encode('abc')))).toBe('ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad');
    // Two blocks, and lengths around the padding edge, against the native digest.
    for (const n of [55, 56, 63, 64, 65, 119, 1000]) {
      const data = new Uint8Array(n).map((_, i) => (i * 31 + 7) & 0xff);
      expect(toHex(sha256(data))).toBe(await sha256Hex(data));
    }
  });
  it('names UTF-8 content the way humd does', async () => {
    const id = await contentId('héllo\n');
    expect(id.size).toBe(7);
    expect(id.sha256).toMatch(/^sha256:[0-9a-f]{64}$/);
  });
  it('formats hex and short hashes', () => {
    expect(toHex(new Uint8Array([0, 15, 255]))).toBe('000fff');
    expect(shortHash('sha256:' + 'a'.repeat(60) + 'bcde')).toBe('aaaaaaaa…bcde');
    expect(shortHash(null)).toBe('');
  });
});

describe('helpers', () => {
  it('extracts a key from pasted text', () => {
    const k = 'hum_' + 'A'.repeat(43);
    expect(extractKey(`  ${k}\n`)).toBe(k);
    expect(extractKey('hum_short')).toBeNull();
    expect(extractKey(k + 'X')).toBeNull();
  });
  it('builds queries with form-style arrays', () => {
    expect(buildQuery({ paths: ['/a/', '/b/'], ref: 'main@3', empty: '', none: undefined })).toBe('?paths=%2Fa%2F%2C%2Fb%2F&ref=main%403');
    expect(buildQuery({ state: [] })).toBe('');
  });
});
