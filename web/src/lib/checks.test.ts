import { describe, expect, it } from 'vitest';
import { checkState, failingChecks, greenRow, healthLine, latestPerCheck, type VersionCheck } from './checks';
import type { Attestation, Repo } from './types';

function att(check: string, status: string, seq: number): Attestation {
  return {
    attestation_id: `a_${check}_${seq}`,
    subject: 'ref_seq',
    repo: 'demo',
    ref: 'main',
    base_seq: seq,
    check,
    status,
    watch: [],
    reporter: 'app:ci',
    key_id: 'k_ci',
    self_reported: false,
    current: true,
    created_at: '2026-12-29T10:00:00Z',
  };
}

function v(seq: number, ...a: Attestation[]): VersionCheck {
  const latest = latestPerCheck(a);
  return { seq, verified: false, state: checkState(latest), latest };
}

const repo: Repo = { name: 'demo', prefix: '/demo/', mode: 'hum', created_at: '2026-12-29T10:00:00Z' };

describe('checks', () => {
  it('keeps the newest result per check', () => {
    const l = latestPerCheck([att('unit', 'fail', 3), att('unit', 'pass', 3), att('build', 'pass', 3)]);
    expect(l.map((a) => `${a.check}:${a.status}`)).toEqual(['unit:fail', 'build:pass']);
    expect(checkState(l)).toBe('fail');
    expect(checkState([])).toBe('none');
  });

  it('reports the first version of the newest run of failures', () => {
    const versions = [v(9, att('unit', 'fail', 9)), v(7, att('unit', 'error', 7)), v(5, att('unit', 'pass', 5)), v(3, att('unit', 'fail', 3))];
    expect(failingChecks(versions)).toEqual([{ check: 'unit', since: 7, seq: 9, summary: undefined, url: undefined }]);
  });

  it('stops at the green line', () => {
    const versions = [v(9, att('unit', 'fail', 9)), { seq: 8, verified: true, state: 'pass' as const, latest: [] }, v(7, att('unit', 'fail', 7))];
    expect(failingChecks(versions)[0]?.since).toBe(9);
  });

  it('says what state a repo is in', () => {
    const green = { repo: 'demo', name: 'main-green', kind: 'green', ref: 'main', seq: 8, moved_by: 'app:ci', attestations: [], moved_at: '' };
    expect(healthLine({ repo, green: null, versions: [], failing: [] }).text).toBe('no changes yet');
    expect(healthLine({ repo, green, versions: [v(9)], failing: [] }).text).toBe('1 not checked yet');
    expect(healthLine({ repo, green, versions: [v(9, att('unit', 'fail', 9))], failing: [{ check: 'unit', since: 9, seq: 9 }] })).toEqual({
      text: 'broken since @9',
      cls: 'r',
    });
  });
  it('finds the newest version the green line covers, also when it names another repo\'s version', () => {
    expect(greenRow([30, 28, 14, 2], 29)).toBe(28);
    expect(greenRow([30, 28], 30)).toBe(30);
    expect(greenRow([30, 28], 5)).toBeNull();
    expect(greenRow([30], null)).toBeNull();
  });
});
