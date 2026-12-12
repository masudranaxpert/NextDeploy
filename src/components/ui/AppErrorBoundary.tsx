import React from 'react';
import { reloadForNewVersion } from '../../lib/lazyRetry';

interface AppErrorBoundaryState {
  error: Error | null;
  reloading: boolean;
}

function isChunkOrStaleError(err: unknown): boolean {
  const msg = String((err as { message?: string })?.message || err || '');
  return (
    msg.includes('dynamically imported module') ||
    msg.includes('Loading chunk') ||
    msg.includes('Importing a module script failed') ||
    msg.includes('ChunkLoadError') ||
    msg.includes('Minified React error #306') ||
    msg.includes('Element type is invalid')
  );
}

export class AppErrorBoundary extends React.Component<
  { children: React.ReactNode },
  AppErrorBoundaryState
> {
  state: AppErrorBoundaryState = { error: null, reloading: false };

  static getDerivedStateFromError(error: Error): AppErrorBoundaryState {
    return { error, reloading: false };
  }

  componentDidCatch(error: Error) {
    if (isChunkOrStaleError(error) && reloadForNewVersion()) {
      this.setState({ reloading: true });
    }
  }

  handleHardReload = () => {
    try {
      sessionStorage.removeItem('nd_chunk_reload_at');
    } catch {
      // ignore
    }
    const url = new URL(window.location.href);
    url.searchParams.set('_nd_r', String(Date.now()));
    window.location.replace(url.toString());
  };

  render() {
    if (!this.state.error) return this.props.children;
    if (this.state.reloading) {
      return (
        <div className="min-h-screen w-full bg-[#09090b] text-zinc-200 flex flex-col items-center justify-center gap-3 px-6 text-center">
          <div className="h-5 w-5 animate-spin rounded-full border-2 border-orange-500/30 border-t-orange-400" />
          <p className="text-sm font-medium">Updating NextDeploy…</p>
          <p className="text-xs text-zinc-400">Loading the latest panel assets.</p>
        </div>
      );
    }

    const stale = isChunkOrStaleError(this.state.error);
    return (
      <div className="min-h-screen w-full bg-[#09090b] text-zinc-100 flex flex-col items-center justify-center gap-4 px-6 text-center">
        <div className="max-w-md rounded-xl border border-white/[0.08] bg-[#111115] p-6 space-y-4 shadow-2xl">
          <h1 className="text-base font-semibold text-zinc-100">
            {stale ? 'Panel updated in the background' : 'Something went wrong'}
          </h1>
          <p className="text-xs leading-relaxed text-zinc-400">
            {stale
              ? 'This tab is still referencing files from an earlier version of NextDeploy. Reload to load the matching bundle.'
              : this.state.error.message || 'An unexpected UI error occurred.'}
          </p>
          <div className="flex items-center justify-center gap-2">
            <button
              type="button"
              onClick={this.handleHardReload}
              className="h-9 rounded-lg bg-zinc-100 px-4 text-xs font-semibold text-zinc-950 hover:bg-white cursor-pointer"
            >
              Reload panel
            </button>
          </div>
        </div>
      </div>
    );
  }
}
