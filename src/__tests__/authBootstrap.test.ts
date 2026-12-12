import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { appsAndDockerApi, clearEarlyBootstrap } from '../lib/api/appsApi';
import { requestJson } from '../lib/api/http';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'content-type': 'application/json' },
  });
}

describe('auth & early bootstrap cache bypass', () => {
  const originalFetch = globalThis.fetch;

  beforeEach(() => {
    (window as unknown as { __ndBoot?: Promise<Response | null> | null }).__ndBoot = undefined;
  });

  afterEach(() => {
    globalThis.fetch = originalFetch;
    vi.restoreAllMocks();
  });

  it('clearEarlyBootstrap clears window.__ndBoot', () => {
    (window as unknown as { __ndBoot?: Promise<Response | null> | null }).__ndBoot = Promise.resolve(null);
    clearEarlyBootstrap();
    expect((window as unknown as { __ndBoot?: Promise<Response | null> | null }).__ndBoot).toBeNull();
  });

  it('bootstrap({ bypassEarly: true }) ignores stale 401 __ndBoot and performs fresh fetch', async () => {
    (window as unknown as { __ndBoot?: Promise<Response | null> | null }).__ndBoot = Promise.resolve(
      jsonResponse({ ok: false, error: 'unauthorized' }, 401)
    );

    const fetchMock = vi.fn().mockResolvedValue(
      jsonResponse({ ok: true, user: { id: 1, username: 'admin', role: 'admin' } }, 200)
    );
    globalThis.fetch = fetchMock as unknown as typeof fetch;

    const res = await appsAndDockerApi.bootstrap({ bypassEarly: true });

    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(fetchMock.mock.calls[0][0]).toBe('/api/panel/bootstrap');
    expect((window as unknown as { __ndBoot?: Promise<Response | null> | null }).__ndBoot).toBeNull();
    expect(res.ok).toBe(true);
    expect(res.data?.user?.username).toBe('admin');
  });

  it('requestJson suppresses nd:unauthorized on bootstrap, login, and setup, but dispatches it on API 401s', async () => {
    const fetchMock = vi.fn().mockImplementation(() => Promise.resolve(jsonResponse({ ok: false, error: 'unauthorized' }, 401)));
    globalThis.fetch = fetchMock as unknown as typeof fetch;

    const unauthSpy = vi.fn();
    window.addEventListener('nd:unauthorized', unauthSpy);

    try {
      await requestJson('/api/panel/bootstrap');
      await requestJson('/login', { method: 'POST', body: '{}' });
      await requestJson('/setup', { method: 'POST', body: '{}' });
      expect(unauthSpy).not.toHaveBeenCalled();

      await requestJson('/api/v1/apps');
      expect(unauthSpy).toHaveBeenCalledTimes(1);
    } finally {
      window.removeEventListener('nd:unauthorized', unauthSpy);
    }
  });
});
