import React, { useEffect, useMemo, useState } from 'react';
import {
  Pin,
  RefreshCw,
  Activity,
  Search,
  Eye,
  EyeOff,
  X,
} from 'lucide-react';
import { toast } from 'sonner';
import { OwnerBadge } from '../../components/ui/OwnerBadge';
import { AppStack, TelemetryPoint } from '../../types/nextdeploy';
import { EvilAreaChart, StatusBadge } from '../../components/ui/Primitives';
import { backendApi } from '../../lib/backendApi';
import { formatDiskMB, isAppStopped, matchesAppSearch } from '../../lib/resourceUtils';
import { usePersistedState } from '../../lib/usePersistedState';

interface MonitorViewProps {
  telemetry: TelemetryPoint[];
  apps: AppStack[];
  hostMemMB?: number;
  hostCPUs?: number;
  onSelectApp?: (appId: string) => void;
  onStreamTick?: () => void;
  onUpdateTelemetry?: (pts: TelemetryPoint[]) => void;
  onLiveMetrics?: (data: any) => void;
}

type SortKey = 'usage' | 'cpu' | 'memory' | 'disk';

const isStringArray = (v: unknown): v is string[] =>
  Array.isArray(v) && v.every((item) => typeof item === 'string');

export const MonitorView: React.FC<MonitorViewProps> = ({
  telemetry,
  apps,
  hostMemMB,
  hostCPUs,
  onSelectApp,
  onStreamTick,
  onUpdateTelemetry,
  onLiveMetrics,
}) => {
  const [pinnedApps, setPinnedApps] = usePersistedState<string[]>('nd_monitor_pinned_apps', [], {
    validate: isStringArray,
  });
  const [monitorSearch, setMonitorSearch] = useState('');
  const [monitorStatusFilter, setMonitorStatusFilter] = useState<
    'all' | 'running' | 'building' | 'stopped'
  >('all');
  const [sortBy, setSortBy] = usePersistedState<SortKey>('nd_monitor_sort_by', 'usage', {
    allowed: ['usage', 'cpu', 'memory', 'disk'],
  });
  const [showCpuChart, setShowCpuChart] = usePersistedState<boolean>('nd_monitor_show_cpu', true);
  const [showMemChart, setShowMemChart] = usePersistedState<boolean>('nd_monitor_show_mem', true);
  const [showNetChart, setShowNetChart] = usePersistedState<boolean>('nd_monitor_show_net', true);
  const [sessionStart, setSessionStart] = useState(() => Date.now());
  const [isLivePaused, setIsLivePaused] = useState(false);

  const fetchLatestMetrics = async () => {
    try {
      const res = await backendApi.metricsHistory();
      if (res.ok && res.data) {
        if (Array.isArray(res.data.history) && res.data.history.length > 0) {
          onUpdateTelemetry?.(res.data.history);
        }
        onLiveMetrics?.(res.data);
      }
    } catch {
      // ignore network errors
    }
  };

  useEffect(() => {
    // Initial fetch on mount; subsequent polling is centralized in App.tsx
    void fetchLatestMetrics();
  }, []);

  const handleRefreshOrResume = () => {
    setSessionStart(Date.now());
    setIsLivePaused(false);
    void fetchLatestMetrics();
    onStreamTick?.();
    toast.success('Telemetry updated — live 5m stream resumed');
  };

  const togglePin = (slug: string) => {
    setPinnedApps((prev) =>
      prev.includes(slug) ? prev.filter((s) => s !== slug) : [...prev, slug]
    );
  };

  const pinnedSet = useMemo(() => new Set(pinnedApps), [pinnedApps]);
  const memScaleMB = hostMemMB && hostMemMB > 0 ? hostMemMB : 4096;
  const cpuScalePct = 100;

  const filteredMonitorApps = useMemo(
    () =>
      apps.filter((app) => {
        if (monitorStatusFilter !== 'all' && app.status !== monitorStatusFilter) return false;
        return matchesAppSearch(app, monitorSearch);
      }),
    [apps, monitorStatusFilter, monitorSearch]
  );

  const sortedApps = useMemo(() => {
    const scoreOf = (app: AppStack) => {
      const cpuNorm = (app.cpuPct || 0) / cpuScalePct;
      const memNorm = (app.memMB || 0) / memScaleMB;
      return cpuNorm * 1.4 + memNorm;
    };

    return [...filteredMonitorApps].sort((a, b) => {
      // 1. Stopped apps always stay at the very bottom
      const aStopped = isAppStopped(a);
      const bStopped = isAppStopped(b);
      if (aStopped !== bStopped) return aStopped ? 1 : -1;

      // 2. Pinned items lead their active/stopped group
      const aPin = pinnedSet.has(a.slug) ? 1 : 0;
      const bPin = pinnedSet.has(b.slug) ? 1 : 0;
      if (aPin !== bPin) return bPin - aPin;

      // 3. Highest resource usage first
      if (sortBy === 'cpu') {
        if (b.cpuPct !== a.cpuPct) return b.cpuPct - a.cpuPct;
        if (b.memMB !== a.memMB) return b.memMB - a.memMB;
      } else if (sortBy === 'memory') {
        if (b.memMB !== a.memMB) return b.memMB - a.memMB;
        if (b.cpuPct !== a.cpuPct) return b.cpuPct - a.cpuPct;
      } else if (sortBy === 'disk') {
        if (b.diskMB !== a.diskMB) return b.diskMB - a.diskMB;
        if (b.memMB !== a.memMB) return b.memMB - a.memMB;
      } else {
        const diff = scoreOf(b) - scoreOf(a);
        if (Math.abs(diff) > 1e-6) return diff;
        if (b.cpuPct !== a.cpuPct) return b.cpuPct - a.cpuPct;
        if (b.memMB !== a.memMB) return b.memMB - a.memMB;
      }
      if (b.diskMB !== a.diskMB) return b.diskMB - a.diskMB;
      return a.name.localeCompare(b.name);
    });
  }, [filteredMonitorApps, pinnedSet, sortBy, memScaleMB, cpuScalePct]);

  const hasTelemetry = telemetry.length > 0;
  const latest = telemetry[telemetry.length - 1] || {
    cpu: 0,
    memory: 0,
    netInMbps: 0,
    netOutMbps: 0,
  };

  const anyChartVisible = showCpuChart || showMemChart || showNetChart;

  return (
    <div className="space-y-4">
      {/* Header Row: Title & Count on Left, Live Stream Status & Refresh on Right */}
      <div className="flex items-center justify-between gap-3">
        <div className="flex items-center gap-2.5 min-w-0">
          <div className="flex h-8 w-8 items-center justify-center rounded-lg border border-white/[0.08] bg-zinc-900 shrink-0">
            <Activity className="h-4 w-4 text-orange-400" />
          </div>
          <div className="flex items-center gap-2 min-w-0">
            <h1 className="text-base font-semibold tracking-tight text-zinc-100 truncate">Monitoring</h1>
            <span className="rounded-md bg-white/[0.06] px-2 py-0.5 font-mono text-xs text-zinc-400 shrink-0">
              {sortedApps.length}
            </span>
          </div>
        </div>

        {/* Live Stream Status & Refresh Button */}
        <div className="flex items-center gap-2 shrink-0">
          {isLivePaused ? (
            <button
              type="button"
              onClick={handleRefreshOrResume}
              className="inline-flex h-9 items-center gap-1.5 rounded-lg border border-amber-500/20 bg-amber-500/10 px-2.5 sm:px-3 text-xs font-medium text-amber-300 hover:bg-amber-500/20 cursor-pointer transition-colors"
              title="Streaming paused after 5m limit. Click to resume."
            >
              <span className="h-1.5 w-1.5 rounded-full bg-amber-400" />
              <span className="hidden sm:inline">Stream paused · </span>Resume
            </button>
          ) : (
            <div
              className="inline-flex h-9 items-center gap-1.5 rounded-lg border border-emerald-500/20 bg-emerald-500/10 px-2.5 sm:px-3 text-xs font-medium text-emerald-400"
              title="Real-time telemetry streaming"
            >
              <span className="h-1.5 w-1.5 rounded-full bg-emerald-400 animate-pulse" />
              <span className="hidden sm:inline">Live stream</span>
              <span className="sm:hidden">Live</span>
            </div>
          )}

          <button
            type="button"
            onClick={handleRefreshOrResume}
            className="inline-flex h-9 items-center justify-center gap-1.5 rounded-lg border border-white/[0.08] bg-zinc-900 px-3 text-xs font-medium text-zinc-200 hover:bg-zinc-800 transition-colors cursor-pointer"
            title="Refresh telemetry"
          >
            <RefreshCw className="h-3.5 w-3.5 text-orange-400" />
            <span className="hidden sm:inline">Refresh</span>
          </button>
        </div>
      </div>

      {/* Toolbar Row: Search + Chart Toggles */}
      <div className="flex flex-col gap-2.5 md:flex-row md:items-center md:justify-between">
        {/* Search input: full width on mobile, w-72 on desktop */}
        <div className="relative w-full md:w-72">
          <Search className="pointer-events-none absolute left-2.5 top-2.5 h-3.5 w-3.5 text-zinc-500" />
          <input
            type="text"
            value={monitorSearch}
            onChange={(e) => setMonitorSearch(e.target.value)}
            placeholder="Search projects, domains, or owner..."
            className="h-9 w-full rounded-lg border border-white/[0.08] bg-[#09090b] pl-8 pr-8 text-xs text-zinc-100 placeholder-zinc-500 focus:border-orange-500/60 focus:outline-none transition-colors"
          />
          {monitorSearch && (
            <button
              type="button"
              onClick={() => setMonitorSearch('')}
              className="absolute right-2.5 top-2.5 rounded text-zinc-500 hover:text-zinc-200 cursor-pointer"
              title="Clear search"
            >
              <X className="h-3.5 w-3.5" />
            </button>
          )}
        </div>

        {/* Chart Visibility Toggles: full width 3-col grid on mobile, inline segmented pill on desktop */}
        <div className="grid grid-cols-3 w-full md:w-auto md:flex md:items-center gap-0.5 rounded-lg border border-white/[0.07] bg-[#09090b] p-0.5">
          <button
            type="button"
            onClick={() => setShowCpuChart((p) => !p)}
            className={`flex items-center justify-center gap-1.5 rounded-md px-3 py-1.5 md:py-1 text-xs font-medium transition-colors cursor-pointer ${
              showCpuChart
                ? 'bg-zinc-800 text-zinc-100 font-semibold shadow-2xs'
                : 'text-zinc-400 hover:text-zinc-200'
            }`}
          >
            {showCpuChart ? <Eye className="h-3.5 w-3.5 text-emerald-400" /> : <EyeOff className="h-3.5 w-3.5 text-zinc-500" />}
            <span>CPU</span>
          </button>
          <button
            type="button"
            onClick={() => setShowMemChart((p) => !p)}
            className={`flex items-center justify-center gap-1.5 rounded-md px-3 py-1.5 md:py-1 text-xs font-medium transition-colors cursor-pointer ${
              showMemChart
                ? 'bg-zinc-800 text-zinc-100 font-semibold shadow-2xs'
                : 'text-zinc-400 hover:text-zinc-200'
            }`}
          >
            {showMemChart ? <Eye className="h-3.5 w-3.5 text-sky-400" /> : <EyeOff className="h-3.5 w-3.5 text-zinc-500" />}
            <span>RAM</span>
          </button>
          <button
            type="button"
            onClick={() => setShowNetChart((p) => !p)}
            className={`flex items-center justify-center gap-1.5 rounded-md px-3 py-1.5 md:py-1 text-xs font-medium transition-colors cursor-pointer ${
              showNetChart
                ? 'bg-zinc-800 text-zinc-100 font-semibold shadow-2xs'
                : 'text-zinc-400 hover:text-zinc-200'
            }`}
          >
            {showNetChart ? <Eye className="h-3.5 w-3.5 text-orange-400" /> : <EyeOff className="h-3.5 w-3.5 text-zinc-500" />}
            <span>Network</span>
          </button>
        </div>
      </div>

      {anyChartVisible && (
        <div
          className={`grid grid-cols-1 gap-3.5 ${
            [showCpuChart, showMemChart, showNetChart].filter(Boolean).length === 3
              ? 'lg:grid-cols-3'
              : [showCpuChart, showMemChart, showNetChart].filter(Boolean).length === 2
                ? 'lg:grid-cols-2'
                : 'lg:grid-cols-1'
          }`}
        >
          {showCpuChart && (
            <div className="rounded-xl border border-white/[0.07] bg-[#111115]/90 p-4">
              <div className="flex items-center justify-between mb-2">
                <div className="flex items-center gap-2">
                  <span className="text-xs font-semibold text-zinc-300">CPU Load</span>
                  <span className="font-mono text-xs font-bold text-emerald-400">
                    {hasTelemetry ? `${latest.cpu}%` : '—'}
                  </span>
                </div>
                <button
                  type="button"
                  onClick={() => setShowCpuChart(false)}
                  className="rounded p-1 text-zinc-500 hover:bg-white/[0.06] hover:text-zinc-200 cursor-pointer"
                  title="Hide CPU chart"
                >
                  <EyeOff className="h-3.5 w-3.5" />
                </button>
              </div>
              <EvilAreaChart
                data={telemetry}
                dataKey="cpu"
                color="#10b981"
                unit="%"
                height={145}
                label="CPU"
              />
            </div>
          )}

          {showMemChart && (
            <div className="rounded-xl border border-white/[0.07] bg-[#111115]/90 p-4">
              <div className="flex items-center justify-between mb-2">
                <div className="flex items-center gap-2">
                  <span className="text-xs font-semibold text-zinc-300">Memory</span>
                  <span className="font-mono text-xs font-bold text-sky-400">
                    {hasTelemetry ? `${latest.memory}%` : '—'}
                  </span>
                </div>
                <button
                  type="button"
                  onClick={() => setShowMemChart(false)}
                  className="rounded p-1 text-zinc-500 hover:bg-white/[0.06] hover:text-zinc-200 cursor-pointer"
                  title="Hide RAM chart"
                >
                  <EyeOff className="h-3.5 w-3.5" />
                </button>
              </div>
              <EvilAreaChart
                data={telemetry}
                dataKey="memory"
                color="#38bdf8"
                unit="%"
                height={145}
                label="Memory"
              />
            </div>
          )}

          {showNetChart && (
            <div className="rounded-xl border border-white/[0.07] bg-[#111115]/90 p-4">
              <div className="flex items-center justify-between mb-2">
                <div className="flex items-center gap-2">
                  <span className="text-xs font-semibold text-zinc-300">Network I/O</span>
                  <span className="font-mono text-xs font-bold text-orange-400">
                    {hasTelemetry ? `${latest.netInMbps} Mbps` : '—'}
                  </span>
                </div>
                <button
                  type="button"
                  onClick={() => setShowNetChart(false)}
                  className="rounded p-1 text-zinc-500 hover:bg-white/[0.06] hover:text-zinc-200 cursor-pointer"
                  title="Hide Network chart"
                >
                  <EyeOff className="h-3.5 w-3.5" />
                </button>
              </div>
              <EvilAreaChart
                data={telemetry}
                dataKey="netInMbps"
                secondaryKey="netOutMbps"
                color="#f97316"
                secondaryColor="#eab308"
                unit=" Mbps"
                height={145}
                label="Inbound"
                secondaryLabel="Outbound"
              />
            </div>
          )}
        </div>
      )}

      <div className="overflow-hidden rounded-xl border border-white/[0.07] bg-[#111115]/90">
        <div className="flex flex-wrap items-center justify-between gap-2 border-b border-white/[0.07] bg-[#09090b]/40 px-4 py-2.5">
          <div className="flex items-center gap-2">
            <span className="text-xs font-semibold text-zinc-200">Project Resource Usage</span>
            <span className="font-mono text-[11px] tabular-nums text-zinc-500">
              ({sortedApps.length} of {apps.length})
            </span>
          </div>
          <div className="flex items-center gap-0.5 rounded-lg border border-white/[0.07] bg-[#09090b] p-0.5">
            {(['all', 'running', 'building', 'stopped'] as const).map((st) => (
              <button
                key={st}
                type="button"
                onClick={() => setMonitorStatusFilter(st)}
                className={`rounded-md px-2 py-0.5 text-[11px] font-medium capitalize transition-colors duration-150 cursor-pointer ${
                  monitorStatusFilter === st
                    ? 'bg-zinc-800 text-zinc-100'
                    : 'text-zinc-400 hover:text-zinc-200'
                }`}
              >
                {st}
              </button>
            ))}
          </div>
        </div>

        <div className="overflow-x-auto">
          <table className="w-full min-w-[640px] table-fixed text-left text-xs">
            <thead>
              <tr className="border-b border-white/[0.07] bg-[#09090b]/60 text-zinc-400">
                <th className="w-[34%] px-4 py-2.5 font-medium">
                  <button
                    type="button"
                    onClick={() => setSortBy('usage')}
                    className="hover:text-zinc-200 transition-colors cursor-pointer"
                  >
                    Project
                  </button>
                </th>
                <th className="w-[18%] px-4 py-2.5 font-medium">Status</th>
                <th className="w-[16%] px-4 py-2.5 font-medium text-right">
                  <button
                    type="button"
                    onClick={() => setSortBy((s) => (s === 'cpu' ? 'usage' : 'cpu'))}
                    className="hover:text-zinc-200 transition-colors cursor-pointer"
                  >
                    CPU{sortBy === 'cpu' ? ' ↓' : ''}
                  </button>
                </th>
                <th className="w-[16%] px-4 py-2.5 font-medium text-right">
                  <button
                    type="button"
                    onClick={() => setSortBy((s) => (s === 'memory' ? 'usage' : 'memory'))}
                    className="hover:text-zinc-200 transition-colors cursor-pointer"
                  >
                    Memory{sortBy === 'memory' ? ' ↓' : ''}
                  </button>
                </th>
                <th className="w-[16%] px-4 py-2.5 font-medium text-right">
                  <button
                    type="button"
                    onClick={() => setSortBy((s) => (s === 'disk' ? 'usage' : 'disk'))}
                    className="hover:text-zinc-200 transition-colors cursor-pointer"
                  >
                    Disk{sortBy === 'disk' ? ' ↓' : ''}
                  </button>
                </th>
              </tr>
            </thead>
            <tbody className="divide-y divide-white/[0.05]">
              {sortedApps.length === 0 ? (
                <tr>
                  <td colSpan={5} className="px-4 py-8 text-center text-xs text-zinc-500">
                    {monitorSearch.trim()
                      ? `No projects match "${monitorSearch.trim()}"`
                      : monitorStatusFilter !== 'all'
                        ? `No ${monitorStatusFilter} projects`
                        : 'No projects deployed yet'}
                  </td>
                </tr>
              ) : (
                sortedApps.map((app) => {
                  const isPinned = pinnedSet.has(app.slug);
                  return (
                    <tr
                      key={app.id}
                      onClick={() => onSelectApp?.(app.id)}
                      className={`hover:bg-white/[0.03] transition-colors ${
                        onSelectApp ? 'cursor-pointer' : ''
                      }`}
                    >
                      <td className="px-4 py-3">
                        <div className="flex items-center gap-2.5 min-w-0">
                          <button
                            type="button"
                            onClick={(e) => {
                              e.stopPropagation();
                              togglePin(app.slug);
                            }}
                            aria-label={isPinned ? `Unpin ${app.name}` : `Pin ${app.name}`}
                            className={`transition-colors duration-150 cursor-pointer ${
                              isPinned ? 'text-orange-400' : 'text-zinc-600 hover:text-zinc-300'
                            }`}
                          >
                            <Pin className="h-3.5 w-3.5" />
                          </button>
                          <div className="min-w-0">
                            <span className="flex items-center gap-1.5">
                              <span className="truncate font-mono font-semibold text-zinc-100">{app.name}</span>
                              <OwnerBadge id={app.ownerId} name={app.owner} role={app.ownerRole} />
                              {app.php && (
                                <span className="shrink-0 rounded border border-violet-500/30 bg-violet-500/10 px-1.5 py-px font-mono text-[10px] font-semibold uppercase text-violet-300">
                                  PHP
                                </span>
                              )}
                            </span>
                            {app.primaryDomain && (
                              <span className="block truncate font-mono text-[10px] text-zinc-500">
                                {app.primaryDomain}
                              </span>
                            )}
                          </div>
                        </div>
                      </td>
                      <td className="px-4 py-3">
                        <StatusBadge status={app.status} />
                      </td>
                      <td className="px-4 py-3 text-right font-mono tabular-nums text-zinc-200">
                        {app.cpuPct}%
                      </td>
                      <td className="px-4 py-3 text-right font-mono tabular-nums text-zinc-200">
                        {app.memMB} MB
                      </td>
                      <td className="px-4 py-3 text-right font-mono tabular-nums text-zinc-400">
                        {formatDiskMB(app.diskMB)}
                      </td>
                    </tr>
                  );
                })
              )}
            </tbody>
          </table>
        </div>
      </div>
    </div>
  );
};
