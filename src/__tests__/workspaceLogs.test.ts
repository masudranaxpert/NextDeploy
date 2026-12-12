import { describe, it, expect } from 'vitest';
import { parseLogLines } from '../features/workspace/utils/useWorkspaceLogs';

function makeIdGen() {
  let seq = 0;
  return () => `log-${++seq}`;
}

describe('parseLogLines', () => {
  it('parses UTC Z timestamps and RFC3339 timezone offsets', () => {
    const entries = parseLogLines(
      [
        '2026-12-12T06:00:00Z server started',
        '2026-12-12T12:00:00.123456+06:00 worker ready',
        '2026-12-12T01:00:00-05:00 db connection open',
      ],
      'web',
      makeIdGen()
    );

    expect(entries).toHaveLength(3);
    expect(entries[0]).toMatchObject({
      timestamp: '2026-12-12T06:00:00Z',
      message: 'server started',
      hasExplicitTimestamp: true,
      container: 'web',
    });
    expect(entries[1]).toMatchObject({
      timestamp: '2026-12-12T12:00:00.123456+06:00',
      message: 'worker ready',
      hasExplicitTimestamp: true,
      container: 'web',
    });
    expect(entries[2]).toMatchObject({
      timestamp: '2026-12-12T01:00:00-05:00',
      message: 'db connection open',
      hasExplicitTimestamp: true,
      container: 'web',
    });
  });

  it('extracts compose and bracket container names without stripping log-level badges', () => {
    const entries = parseLogLines(
      [
        'web-1 | GET /health 200',
        '[worker] processed job #42',
        '[INFO] listening on :8080',
        '[ERROR] upstream connection refused',
        '[WARN] disk usage at 85%',
      ],
      'app',
      makeIdGen()
    );

    expect(entries).toHaveLength(5);
    expect(entries[0]).toMatchObject({ container: 'web-1', message: 'GET /health 200' });
    expect(entries[1]).toMatchObject({ container: 'worker', message: 'processed job #42' });
    expect(entries[2]).toMatchObject({ container: 'app', level: 'info', message: '[INFO] listening on :8080' });
    expect(entries[3]).toMatchObject({ container: 'app', level: 'error', message: '[ERROR] upstream connection refused' });
    expect(entries[4]).toMatchObject({ container: 'app', level: 'warn', message: '[WARN] disk usage at 85%' });
  });
});
