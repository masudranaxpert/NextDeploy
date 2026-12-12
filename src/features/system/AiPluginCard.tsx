import React, { useCallback, useEffect, useRef, useState } from 'react';
import { Cpu, Download, RefreshCw } from 'lucide-react';
import { toast } from 'sonner';
import { ShadcnSwitch } from '../../components/ui/Primitives';
import { backendApi } from '../../lib/backendApi';
import type { AiPluginStatus } from '../../lib/api/aiApi';

const fmtMb = (mb?: number) => (!mb ? '0 MB' : mb >= 1024 ? `${(mb / 1024).toFixed(1)} GB` : `${mb} MB`);

interface AiPluginCardProps {
  /** Called whenever AI becomes usable or stops being usable, so the menu can follow. */
  onStateChange?: (enabled: boolean, installing: boolean) => void;
}

/** Settings card that installs, updates, or removes the optional AI assistant. */
export const AiPluginCard: React.FC<AiPluginCardProps> = ({ onStateChange }) => {
  const [st, setSt] = useState<AiPluginStatus | null>(null);
  const [busy, setBusy] = useState(false);
  const [checking, setChecking] = useState(false);
  const pollRef = useRef<number | null>(null);
  const inFlightRef = useRef(false);
  const mountedRef = useRef(true);
  const notifyRef = useRef(onStateChange);
  notifyRef.current = onStateChange;

  const apply = useCallback((next: AiPluginStatus) => {
    if (!mountedRef.current) return;
    setSt(next);
    notifyRef.current?.(next.enabled, next.installing);
  }, []);

  const load = useCallback(
    async (checkUpdate = false) => {
      if (inFlightRef.current && !checkUpdate) return undefined;
      inFlightRef.current = true;
      try {
        const res = await backendApi.aiPluginStatus(checkUpdate);
        if (res.ok && res.data?.plugin) {
          apply(res.data.plugin);
          return res.data.plugin;
        }
        return undefined;
      } finally {
        inFlightRef.current = false;
      }
    },
    [apply]
  );

  useEffect(() => {
    mountedRef.current = true;
    void load(false);
    return () => {
      mountedRef.current = false;
      if (pollRef.current) {
        window.clearInterval(pollRef.current);
        pollRef.current = null;
      }
    };
  }, [load]);

  // Follow a running download until it ends.
  useEffect(() => {
    if (!st?.installing) {
      if (pollRef.current) {
        window.clearInterval(pollRef.current);
        pollRef.current = null;
      }
      return;
    }
    if (pollRef.current) return;
    pollRef.current = window.setInterval(async () => {
      const next = await load(false);
      if (!mountedRef.current) return;
      if (next && !next.installing) {
        if (next.enabled) toast.success(`AI assistant is ready (omp ${next.version || next.target})`);
        else if (next.error) toast.error(next.error);
      }
    }, 1500);
    return () => {
      if (pollRef.current) {
        window.clearInterval(pollRef.current);
        pollRef.current = null;
      }
    };
  }, [st?.installing, load]);

  const enable = async () => {
    setBusy(true);
    const res = await backendApi.aiPluginEnable();
    if (!mountedRef.current) return;
    setBusy(false);
    if (res.ok && res.data?.plugin) apply(res.data.plugin);
    else toast.error(res.error || 'Could not enable the AI assistant');
  };

  const checkUpdates = async () => {
    setChecking(true);
    const next = await load(true);
    if (!mountedRef.current) return;
    setChecking(false);
    if (!next) {
      toast.error('Could not check for omp updates');
      return;
    }
    if (next.update_available && next.latest_version) {
      toast.info(`Update available: omp ${next.latest_version}`);
    } else {
      toast.success(`omp ${next.version || next.target} is up to date`);
    }
  };

  const updateEngine = async (targetVersion?: string) => {
    setBusy(true);
    const res = await backendApi.aiPluginUpdate(targetVersion);
    if (!mountedRef.current) return;
    setBusy(false);
    if (res.ok && res.data?.plugin) {
      apply(res.data.plugin);
      toast.info(`Updating omp to ${targetVersion || res.data.plugin.target}…`);
    } else {
      toast.error(res.error || 'Could not update the AI assistant');
    }
  };

  const disable = async (purge: boolean) => {
    const size = fmtMb(st?.disk_mb);
    const question = purge
      ? 'Delete the AI assistant and all of its data? This removes the engine, the tools it downloaded, every chat, login and stored API key. This cannot be undone.'
      : `Turn off the AI assistant? The engine and the tools it downloaded (${size}) are removed. Chats, logins and API keys are kept, so turning it on again needs no new setup.`;
    if (!window.confirm(question)) return;
    setBusy(true);
    const res = await backendApi.aiPluginDisable(purge);
    if (!mountedRef.current) return;
    setBusy(false);
    if (res.ok && res.data?.plugin) {
      apply(res.data.plugin);
      toast.success(purge ? 'AI assistant and its data deleted' : 'AI assistant turned off');
    } else {
      toast.error(res.error || 'Could not turn off the AI assistant');
    }
  };

  const cleanAntigravity = async () => {
    const size = fmtMb(st?.antigravity_mb);
    if (
      !window.confirm(
        `Delete the Antigravity CLI (${size})? It is only used by the Gemini / Antigravity provider and is downloaded again the next time you use it. Your login is kept.`
      )
    )
      return;
    setBusy(true);
    const res = await backendApi.aiCleanAntigravity();
    if (!mountedRef.current) return;
    setBusy(false);
    if (res.ok && res.data?.plugin) {
      apply(res.data.plugin);
      toast.success(`Antigravity CLI removed, ${fmtMb(res.data.freed_mb)} freed`);
    } else {
      toast.error(res.error || 'Could not remove the Antigravity CLI');
    }
  };

  const on = Boolean(st?.wanted);
  const installing = Boolean(st?.installing);
  const version = st?.version || st?.target || '';
  const candidateUpdate =
    st?.latest_version && st.latest_version !== st.version
      ? st.latest_version
      : st?.version && st?.target && st.version !== st.target && st.target !== 'latest'
        ? st.target
        : '';
  const hasUpdate = Boolean(st?.update_available || (st?.enabled && candidateUpdate && st?.source === 'plugin'));
  const needsRetry = Boolean(st?.wanted && !st?.installed && !installing);

  return (
    <div className="rounded-xl border border-white/[0.07] bg-[#111115]/90 p-4 sm:p-5 space-y-4">
      <div className="flex items-center justify-between gap-3">
        <div className="flex items-center gap-2.5 min-w-0">
          <div className="flex h-8 w-8 shrink-0 items-center justify-center rounded-lg bg-orange-500/10 text-orange-400 border border-orange-500/20">
            <Cpu className="h-4 w-4" />
          </div>
          <div className="min-w-0">
            <h2 className="text-sm font-semibold text-zinc-100 truncate">AI assistant</h2>
            <p className="text-[11px] text-zinc-400 truncate">Optional. Installed only when you turn it on.</p>
          </div>
        </div>
        <ShadcnSwitch
          checked={on}
          disabled={!st || busy || installing}
          onChange={(next) => void (next ? enable() : disable(false))}
        />
      </div>

      <div className="space-y-2.5 text-xs">
        {installing ? (
          <div className="rounded-lg border border-white/[0.06] bg-[#09090b] p-3 space-y-2">
            <div className="flex items-center justify-between font-mono text-[11px]">
              <span className="text-zinc-400">Downloading omp {st?.target}</span>
              <span className="text-zinc-200">{st?.progress ?? 0}%</span>
            </div>
            <div className="h-1.5 w-full overflow-hidden rounded-full bg-zinc-800">
              <div
                className="h-full rounded-full bg-orange-400 transition-[width] duration-500"
                style={{ width: `${Math.max(2, st?.progress ?? 0)}%` }}
              />
            </div>
          </div>
        ) : st?.enabled ? (
          <>
            <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-white/[0.06] bg-[#09090b] p-3 font-mono text-[11px]">
              <span className="text-zinc-400">Engine</span>
              <div className="flex items-center gap-2">
                <span className="text-zinc-200 font-semibold">
                  omp {version}
                  {st.source === 'system' ? ' (bundled)' : ''}
                </span>
                <button
                  type="button"
                  disabled={busy || checking}
                  onClick={() => void checkUpdates()}
                  title="Check for latest omp release"
                  className="inline-flex h-6 items-center gap-1 rounded border border-white/[0.08] bg-zinc-900 px-2 font-sans text-[11px] font-medium text-zinc-300 hover:bg-zinc-800 disabled:opacity-50 cursor-pointer"
                >
                  <RefreshCw className={`h-3 w-3 ${checking ? 'animate-spin' : ''}`} />
                  Check
                </button>
              </div>
            </div>
            {hasUpdate && (
              <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-orange-500/25 bg-orange-500/[0.07] p-3">
                <div className="min-w-0">
                  <span className="block font-medium text-orange-200">
                    Newer engine available ({candidateUpdate || st.target})
                  </span>
                  <span className="block text-[11px] text-zinc-400 mt-0.5">
                    Chats, logins and stored API keys stay intact during update.
                  </span>
                </div>
                <button
                  type="button"
                  disabled={busy}
                  onClick={() => void updateEngine(candidateUpdate || st.target)}
                  className="inline-flex h-7 shrink-0 items-center gap-1.5 rounded-md bg-zinc-100 px-3 text-[11px] font-semibold text-zinc-950 hover:bg-white disabled:opacity-50 cursor-pointer"
                >
                  <Download className="h-3.5 w-3.5" />
                  Update to {candidateUpdate || st.target}
                </button>
              </div>
            )}
            <div className="flex items-center justify-between rounded-lg border border-white/[0.06] bg-[#09090b] p-3 font-mono text-[11px]">
              <span className="text-zinc-400">Disk used</span>
              <span className="text-zinc-200 font-semibold">{fmtMb(st.disk_mb)}</span>
            </div>
            {st.antigravity_mb > 0 && (
              <div className="flex items-center justify-between gap-3 rounded-lg border border-white/[0.06] bg-[#09090b] p-3">
                <div className="min-w-0">
                  <span className="block font-mono text-[11px] text-zinc-400">Antigravity CLI</span>
                  <span className="block text-[11px] text-zinc-400 mt-0.5">
                    Used only by the Gemini / Antigravity provider
                  </span>
                </div>
                <div className="flex shrink-0 items-center gap-2.5">
                  <span className="font-mono text-[11px] font-semibold text-zinc-200">{fmtMb(st.antigravity_mb)}</span>
                  <button
                    type="button"
                    disabled={busy}
                    onClick={() => void cleanAntigravity()}
                    className="h-7 rounded-md border border-white/[0.08] bg-zinc-900 px-2.5 text-[11px] font-medium text-zinc-300 hover:bg-zinc-800 disabled:opacity-50 cursor-pointer"
                  >
                    Clean
                  </button>
                </div>
              </div>
            )}
          </>
        ) : needsRetry ? (
          <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-amber-500/25 bg-amber-500/[0.07] p-3">
            <div className="min-w-0">
              <span className="block font-medium text-amber-200">AI engine is enabled, but binary is missing</span>
              <span className="block text-[11px] text-zinc-400 mt-0.5">
                Retry downloading omp {st?.target} to finish setup.
              </span>
            </div>
            <button
              type="button"
              disabled={busy}
              onClick={() => void enable()}
              className="inline-flex h-7 shrink-0 items-center gap-1.5 rounded-md bg-zinc-100 px-3 text-[11px] font-semibold text-zinc-950 hover:bg-white disabled:opacity-50 cursor-pointer"
            >
              <Download className="h-3.5 w-3.5" />
              Retry download
            </button>
          </div>
        ) : (
          <p className="rounded-lg border border-white/[0.06] bg-[#09090b] p-3 text-[11px] leading-relaxed text-zinc-400">
            Turning it on downloads the omp engine {st?.target ? `(${st.target}, about 300 MB)` : ''} for this
            server and verifies its checksum. Turning it off removes the engine and the tools it downloaded.
          </p>
        )}

        {st?.error && !installing && (
          <p className="rounded-lg border border-rose-500/20 bg-rose-500/[0.06] p-3 text-[11px] text-rose-200 break-words">
            {st.error}
          </p>
        )}

        {!installing && st && (
          <div className="flex justify-end">
            <button
              type="button"
              disabled={busy}
              onClick={() => void disable(true)}
              className="text-[11px] text-zinc-400 hover:text-rose-300 disabled:opacity-50 cursor-pointer"
            >
              Delete all AI data
            </button>
          </div>
        )}
      </div>
    </div>
  );
};
