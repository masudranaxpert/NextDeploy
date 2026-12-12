import { lazy, type ComponentType } from 'react';

const RELOAD_KEY = 'nd_chunk_reload_at';

function isChunkLoadMessage(msg: string): boolean {
  return (
    msg.includes('dynamically imported module') ||
    msg.includes('Loading chunk') ||
    msg.includes('Importing a module script failed') ||
    msg.includes('ChunkLoadError') ||
    msg.includes('Minified React error #306')
  );
}

/**
 * Reloads the page once when a piece of the app cannot be downloaded. That happens when the panel
 * was updated while this tab stayed open: the old file names are gone, the new page has the new ones.
 * A guard stops a reload loop when the server itself is down.
 */
export function reloadForNewVersion(bustCache = false): boolean {
  try {
    const last = Number(sessionStorage.getItem(RELOAD_KEY) || 0);
    if (Date.now() - last < 15000) return false;
    sessionStorage.setItem(RELOAD_KEY, String(Date.now()));
  } catch {
    // storage blocked: still reload once, the browser will not loop on its own
  }
  if (bustCache) {
    const url = new URL(window.location.href);
    url.searchParams.set('_nd_v', String(Date.now()));
    window.location.replace(url.toString());
  } else {
    window.location.reload();
  }
  return true;
}

// Auto-recover stale tabs when a chunk hash was replaced after a server deployment
if (typeof window !== 'undefined') {
  window.addEventListener('error', (event) => {
    if (event?.message && isChunkLoadMessage(event.message)) {
      reloadForNewVersion();
    }
  });
  window.addEventListener('unhandledrejection', (event) => {
    const msg = String(event?.reason?.message || event?.reason || '');
    if (msg && isChunkLoadMessage(msg)) {
      reloadForNewVersion();
    }
  });
}

/** React.lazy that recovers from a missing chunk after an update, and supports instant on-hover .preload() */
export function lazyRetry<T extends ComponentType<any>>(factory: () => Promise<{ default: T }>) {
  const Component = lazy(async () => {
    try {
      const mod = await factory();
      if (!mod || !mod.default) {
        if (reloadForNewVersion(true)) return new Promise<{ default: T }>(() => {});
        throw new Error('Component failed to load after update (stale cache)');
      }
      return mod;
    } catch (err) {
      if (reloadForNewVersion()) return new Promise<{ default: T }>(() => {}); // page is reloading
      throw err;
    }
  }) as React.LazyExoticComponent<T> & { preload: () => Promise<any> };

  Component.preload = () => {
    return factory().catch(() => {});
  };

  return Component;
}
