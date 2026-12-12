import { Suspense } from 'react';
import { render, screen, fireEvent, waitFor, cleanup } from '@testing-library/react';
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { lazyRetry, reloadForNewVersion } from '../lib/lazyRetry';
import { AppErrorBoundary } from '../components/ui/AppErrorBoundary';

describe('lazyRetry & AppErrorBoundary (#306 / stale cache defense)', () => {
  const originalLocation = window.location;
  let reloadMock: ReturnType<typeof vi.fn>;
  let replaceMock: ReturnType<typeof vi.fn>;
  let consoleErrorSpy: ReturnType<typeof vi.spyOn>;

  beforeEach(() => {
    sessionStorage.clear();
    reloadMock = vi.fn();
    replaceMock = vi.fn();
    consoleErrorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    Object.defineProperty(window, 'location', {
      value: {
        href: 'http://localhost/overview',
        pathname: '/overview',
        search: '',
        reload: reloadMock,
        replace: replaceMock,
      },
      writable: true,
      configurable: true,
    });
  });

  afterEach(() => {
    cleanup();
    consoleErrorSpy.mockRestore();
    Object.defineProperty(window, 'location', {
      value: originalLocation,
      writable: true,
      configurable: true,
    });
  });

  it('triggers cache-busting reload instead of returning undefined when lazy module lacks default export', async () => {
    const BadLazy = lazyRetry(() => Promise.resolve({ default: undefined as any }));
    render(
      <Suspense fallback={<div data-testid="loading">Loading…</div>}>
        <BadLazy />
      </Suspense>
    );

    await waitFor(() => {
      expect(replaceMock).toHaveBeenCalledTimes(1);
    });
    const nextUrl = String(replaceMock.mock.calls[0][0]);
    expect(nextUrl).toContain('_nd_v=');
    expect(screen.getByTestId('loading')).toBeInTheDocument();
  });

  it('throws stale-cache error when reload guard blocks rapid reload loop', async () => {
    sessionStorage.setItem('nd_chunk_reload_at', String(Date.now()));
    const BadLazy = lazyRetry(() => Promise.resolve({ default: undefined as any }));

    render(
      <AppErrorBoundary>
        <Suspense fallback={<div>Loading…</div>}>
          <BadLazy />
        </Suspense>
      </AppErrorBoundary>
    );

    await waitFor(() => {
      expect(screen.getByText('Something went wrong')).toBeInTheDocument();
    });
    expect(screen.getByText('Component failed to load after update (stale cache)')).toBeInTheDocument();
    expect(replaceMock).not.toHaveBeenCalled();
  });

  it('AppErrorBoundary catches Minified React error #306 and auto-reloads when guard allows', () => {
    function Throw306(): never {
      throw new Error('Minified React error #306');
    }

    render(
      <AppErrorBoundary>
        <Throw306 />
      </AppErrorBoundary>
    );

    expect(reloadMock).toHaveBeenCalledTimes(1);
    expect(screen.getByText('Updating NextDeploy…')).toBeInTheDocument();
  });

  it('AppErrorBoundary shows Reload panel fallback when guard prevents reload loop', () => {
    sessionStorage.setItem('nd_chunk_reload_at', String(Date.now()));
    function Throw306(): never {
      throw new Error('Minified React error #306');
    }

    render(
      <AppErrorBoundary>
        <Throw306 />
      </AppErrorBoundary>
    );

    expect(reloadMock).not.toHaveBeenCalled();
    expect(screen.getByText('Panel updated in the background')).toBeInTheDocument();
    const btn = screen.getByRole('button', { name: 'Reload panel' });
    fireEvent.click(btn);
    expect(replaceMock).toHaveBeenCalledTimes(1);
    expect(String(replaceMock.mock.calls[0][0])).toContain('_nd_r=');
    expect(sessionStorage.getItem('nd_chunk_reload_at')).toBeNull();
  });

  it('reloadForNewVersion respects 15s debounce', () => {
    expect(reloadForNewVersion()).toBe(true);
    expect(reloadMock).toHaveBeenCalledTimes(1);
    expect(reloadForNewVersion()).toBe(false);
    expect(reloadMock).toHaveBeenCalledTimes(1);
  });
});
