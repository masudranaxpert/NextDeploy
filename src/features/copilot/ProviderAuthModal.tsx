import React, { useEffect, useMemo, useState } from 'react';
import {
  CheckIcon,
  CopyIcon,
  CpuIcon,
  ExternalLinkIcon,
  EyeIcon,
  EyeOffIcon,
  KeyRoundIcon,
  Loader2Icon,
  LogInIcon,
  PlusIcon,
  SearchIcon,
  SlidersHorizontalIcon,
  Trash2Icon,
  XIcon,
} from 'lucide-react';
import { toast } from 'sonner';

import { copyToClipboard } from '@/lib/clipboard';
import { requestJson } from '@/lib/api/http';
import { cn } from '@/lib/utils';
import type {
  BusyMode,
  CopilotSecret,
  EngineSettings,
  LoginProvider,
  OAuthPrompt,
  ProvidersConfig,
  ProviderStatus,
} from './types';

interface ProviderAuthModalProps {
  isOpen: boolean;
  onClose: () => void;
  providers: ProvidersConfig | null;
  loginProviders: LoginProvider[];
  oauthPrompt: OAuthPrompt | null;
  oauthError?: string | null;
  onClearOAuthError?: () => void;
  onStartOAuth: (providerId: string) => void;
  onSubmitOAuthInput: (id: string, value: string) => Promise<boolean>;
  onRemoveProvider: (providerId: string) => Promise<void>;
  onSaveProviders?: (keys: Record<string, string>) => Promise<boolean>;
  engineSettings?: EngineSettings;
  onSetEngineSetting?: (key: 'fast_mode' | 'auto_compaction' | 'auto_retry', enabled: boolean) => Promise<void>;
  busyMode?: BusyMode;
  onBusyModeChange?: (mode: BusyMode) => void | Promise<void>;
  initialTab?: 'providers' | 'settings' | 'secrets';
}

interface ApiKeySpec {
  id: string;
  key: string;
  statusKey: string;
  name: string;
  placeholder: string;
  isSecret: boolean;
  actionLabel?: string;
}

const API_KEY_PROVIDERS: ApiKeySpec[] = [
  { id: 'anthropic', key: 'anthropic_api_key', statusKey: 'anthropic', name: 'Anthropic', placeholder: 'sk-ant-...', isSecret: true },
  { id: 'openai', key: 'openai_api_key', statusKey: 'openai', name: 'OpenAI', placeholder: 'sk-...', isSecret: true },
  { id: 'gemini', key: 'gemini_api_key', statusKey: 'gemini', name: 'Google Gemini', placeholder: 'AIza...', isSecret: true },
  { id: 'openrouter', key: 'openrouter_api_key', statusKey: 'openrouter', name: 'OpenRouter', placeholder: 'sk-or-...', isSecret: true },
  { id: 'deepseek', key: 'deepseek_api_key', statusKey: 'deepseek', name: 'DeepSeek', placeholder: 'sk-...', isSecret: true },
  { id: 'xai', key: 'xai_api_key', statusKey: 'xai', name: 'xAI (Grok)', placeholder: 'xai-...', isSecret: true },
  { id: 'groq', key: 'groq_api_key', statusKey: 'groq', name: 'Groq', placeholder: 'gsk_...', isSecret: true },
  { id: 'mistral', key: 'mistral_api_key', statusKey: 'mistral', name: 'Mistral', placeholder: 'API key...', isSecret: true },
  { id: 'ollama', key: 'ollama_host', statusKey: 'ollama', name: 'Ollama (Local)', placeholder: 'http://127.0.0.1:11434', isSecret: false, actionLabel: 'Endpoint' },
  { id: 'custom_base_url', key: 'custom_base_url', statusKey: 'custom_base_url', name: 'Custom OpenAI Endpoint', placeholder: 'https://api.example.com/v1', isSecret: false, actionLabel: 'Endpoint' },
];

interface UnifiedProvider {
  id: string;
  name: string;
  oauth?: LoginProvider;
  apiSpec?: ApiKeySpec;
  apiStatus?: ProviderStatus;
  connected: boolean;
}

const btn =
  'inline-flex h-8 items-center justify-center gap-1.5 rounded-[4px] px-3 text-[12.5px] transition-colors outline-none focus-visible:ring-2 focus-visible:ring-ring/60 disabled:pointer-events-none disabled:opacity-50 cursor-pointer';

function SettingToggleRow({
  label,
  description,
  checked,
  disabled,
  onToggle,
}: {
  label: string;
  description: string;
  checked: boolean;
  disabled?: boolean;
  onToggle: (next: boolean) => void;
}) {
  return (
    <button
      type="button"
      role="switch"
      aria-checked={checked}
      disabled={disabled}
      onClick={() => onToggle(!checked)}
      className="glass-control flex w-full items-center justify-between gap-3 rounded-[6px] px-3 py-2.5 text-left transition-colors hover:bg-accent/40 disabled:opacity-50 cursor-pointer"
    >
      <div className="min-w-0 flex-1">
        <p className="text-[13px] font-medium text-foreground">{label}</p>
        <p className="text-[11.5px] text-muted-foreground">{description}</p>
      </div>
      <span
        aria-hidden
        className={cn(
          'relative inline-flex h-5 w-9 shrink-0 items-center rounded-full border transition-colors',
          checked ? 'border-primary/40 bg-primary/80' : 'border-border bg-background/60'
        )}
      >
        <span
          className={cn(
            'inline-block size-3.5 rounded-full bg-white shadow transition-transform',
            checked ? 'translate-x-4.5' : 'translate-x-0.5'
          )}
        />
      </span>
    </button>
  );
}

export const ProviderAuthModal: React.FC<ProviderAuthModalProps> = ({
  isOpen,
  onClose,
  providers,
  loginProviders,
  oauthPrompt,
  oauthError,
  onClearOAuthError,
  onStartOAuth,
  onSubmitOAuthInput,
  onRemoveProvider,
  onSaveProviders,
  engineSettings,
  onSetEngineSetting,
  busyMode = 'steer',
  onBusyModeChange,
  initialTab = 'providers',
}) => {
  const [activeTab, setActiveTab] = useState<'providers' | 'settings' | 'secrets'>(initialTab);
  const [query, setQuery] = useState('');
  const [busy, setBusy] = useState<string | null>(null);
  const [code, setCode] = useState('');
  const [expandedKeyId, setExpandedKeyId] = useState<string | null>(null);
  const [apiKeyDrafts, setApiKeyDrafts] = useState<Record<string, string>>({});
  const [revealedApiKeys, setRevealedApiKeys] = useState<Record<string, boolean>>({});

  // Secrets management state
  const [secrets, setSecrets] = useState<CopilotSecret[]>([]);
  const [loadingSecrets, setLoadingSecrets] = useState(false);
  const [newKey, setNewKey] = useState('');
  const [newVal, setNewVal] = useState('');
  const [showNewVal, setShowNewVal] = useState(false);
  const [revealedSecrets, setRevealedSecrets] = useState<Record<string, boolean>>({});
  const [copiedKey, setCopiedKey] = useState<string | null>(null);
  const copyTimerRef = React.useRef<number | null>(null);

  useEffect(() => {
    return () => {
      if (copyTimerRef.current !== null) window.clearTimeout(copyTimerRef.current);
    };
  }, []);

  useEffect(() => {
    if (oauthPrompt || oauthError) setBusy(null);
  }, [oauthPrompt, oauthError]);

  useEffect(() => {
    if (!busy || oauthPrompt) return;
    const matched = loginProviders.find((p) => p.id === busy);
    if (matched?.authenticated) setBusy(null);
  }, [loginProviders, busy, oauthPrompt]);

  useEffect(() => {
    if (!isOpen) return;
    const onKey = (e: KeyboardEvent) => e.key === 'Escape' && onClose();
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [isOpen, onClose]);

  useEffect(() => {
    if (!isOpen || activeTab !== 'secrets') return;
    let mounted = true;
    setLoadingSecrets(true);
    requestJson<{ secrets: CopilotSecret[] }>('/api/v1/copilot/secrets')
      .then((res) => {
        if (mounted && res.ok && res.data?.secrets) {
          setSecrets(res.data.secrets);
        }
      })
      .catch(() => {})
      .finally(() => {
        if (mounted) setLoadingSecrets(false);
      });
    return () => {
      mounted = false;
    };
  }, [isOpen, activeTab]);

  const getProviderStatus = (id: string) =>
    (providers as Record<string, ProviderStatus | undefined> | null)?.[id];

  const { connected, available } = useMemo(() => {
    const map = new Map<string, UnifiedProvider>();

    for (const spec of API_KEY_PROVIDERS) {
      const apiStatus = getProviderStatus(spec.statusKey);
      map.set(spec.id, {
        id: spec.id,
        name: spec.name,
        apiSpec: spec,
        apiStatus,
        connected: Boolean(apiStatus?.configured),
      });
    }

    for (const lp of loginProviders) {
      const existing = map.get(lp.id);
      if (existing) {
        existing.oauth = lp;
        existing.connected = existing.connected || lp.authenticated;
      } else {
        const apiStatus = getProviderStatus(lp.id);
        map.set(lp.id, {
          id: lp.id,
          name: lp.name,
          oauth: lp,
          apiStatus,
          connected: lp.authenticated || Boolean(apiStatus?.configured),
        });
      }
    }

    const q = query.trim().toLowerCase();
    const matches = (item: UnifiedProvider) =>
      !q || item.name.toLowerCase().includes(q) || item.id.toLowerCase().includes(q);

    const all = Array.from(map.values()).sort((a, b) => a.name.localeCompare(b.name));
    return {
      connected: all.filter((item) => item.connected && matches(item)),
      available: all.filter((item) => !item.connected && matches(item)),
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [loginProviders, providers, query]);

  const totalConnected = useMemo(() => {
    const ids = new Set<string>();
    for (const lp of loginProviders) {
      if (lp.authenticated) ids.add(lp.id);
    }
    for (const spec of API_KEY_PROVIDERS) {
      if (getProviderStatus(spec.statusKey)?.configured) ids.add(spec.id);
    }
    return ids.size;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [loginProviders, providers]);

  if (!isOpen) return null;

  const submitCode = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!oauthPrompt || !code.trim()) return;
    setBusy('code');
    await onSubmitOAuthInput(oauthPrompt.id, code.trim());
    setBusy(null);
    setCode('');
  };

  const handleSaveApiKey = async (spec: ApiKeySpec, overrideValue?: string) => {
    if (!onSaveProviders) return;
    const val = overrideValue !== undefined ? overrideValue : (apiKeyDrafts[spec.key] || '').trim();
    if (overrideValue === undefined && !val) {
      toast.error(`Enter a ${spec.name} value first`);
      return;
    }
    setBusy(`key-${spec.key}`);
    try {
      const ok = await onSaveProviders({ [spec.key]: val });
      if (ok) {
        toast.success(val ? `Saved ${spec.name}` : `Cleared ${spec.name}`);
        setApiKeyDrafts((prev) => ({ ...prev, [spec.key]: '' }));
        setExpandedKeyId((prev) => (prev === spec.id ? null : prev));
      }
    } finally {
      setBusy(null);
    }
  };

  const handleAddSecret = async (e: React.FormEvent) => {
    e.preventDefault();
    const cleanKey = newKey.trim();
    const cleanVal = newVal.trim();
    if (!cleanKey) {
      toast.error('Secret name is required');
      return;
    }
    if (!/^[A-Za-z_][A-Za-z0-9_]*$/.test(cleanKey)) {
      toast.error('Invalid name: letters, numbers, and underscores only');
      return;
    }
    if (!cleanVal) {
      toast.error('Secret value is required');
      return;
    }

    setBusy('add-secret');
    try {
      const res = await requestJson<{ ok: boolean; name: string }>('/api/v1/copilot/secrets', {
        method: 'POST',
        body: JSON.stringify({ name: cleanKey, value: cleanVal }),
      });
      if (res.ok) {
        toast.success(`Secret ${cleanKey} saved`);
        setNewKey('');
        setNewVal('');
        setShowNewVal(false);
        const listRes = await requestJson<{ secrets: CopilotSecret[] }>('/api/v1/copilot/secrets');
        if (listRes.ok && listRes.data?.secrets) {
          setSecrets(listRes.data.secrets);
        }
      } else {
        toast.error(res.error || 'Failed to save secret');
      }
    } finally {
      setBusy(null);
    }
  };

  const handleDeleteSecret = async (name: string) => {
    if (!confirm(`Delete secret ${name}?`)) return;
    setBusy(`del-${name}`);
    try {
      const res = await requestJson<{ ok: boolean }>(`/api/v1/copilot/secrets/${encodeURIComponent(name)}`, {
        method: 'DELETE',
      });
      if (res.ok) {
        toast.success(`Secret ${name} removed`);
        setSecrets((prev) => prev.filter((s) => s.name !== name));
      } else {
        toast.error(res.error || 'Failed to delete secret');
      }
    } finally {
      setBusy(null);
    }
  };

  const handleCopySecret = async (name: string, value: string) => {
    const ok = await copyToClipboard(value);
    if (ok) {
      setCopiedKey(name);
      toast.success(`Copied ${name} to clipboard`);
      if (copyTimerRef.current !== null) window.clearTimeout(copyTimerRef.current);
      copyTimerRef.current = window.setTimeout(() => setCopiedKey(null), 2000);
    } else {
      toast.error('Could not copy to clipboard');
    }
  };

  const toggleReveal = (name: string) => {
    setRevealedSecrets((prev) => ({ ...prev, [name]: !prev[name] }));
  };

  const renderInlineKeyEditor = (item: UnifiedProvider) => {
    const spec = item.apiSpec;
    if (!spec || expandedKeyId !== item.id) return null;
    const draft = apiKeyDrafts[spec.key] ?? '';
    const isBusy = busy === `key-${spec.key}`;
    const revealed = !!revealedApiKeys[spec.key];
    const configured = Boolean(item.apiStatus?.configured);

    return (
      <div className="mt-2 flex items-center gap-2 border-t border-border/40 pt-2">
        <div className="relative min-w-0 flex-1">
          <input
            type={spec.isSecret && !revealed ? 'password' : 'text'}
            spellCheck={false}
            autoComplete="off"
            autoFocus
            value={draft}
            onChange={(e) => setApiKeyDrafts((prev) => ({ ...prev, [spec.key]: e.target.value }))}
            onKeyDown={(e) => {
              if (e.key === 'Enter' && draft.trim() && !isBusy) {
                e.preventDefault();
                void handleSaveApiKey(spec);
              }
            }}
            placeholder={configured ? 'Enter new value to replace…' : spec.placeholder}
            className="h-8 w-full rounded-[4px] bg-background/60 pl-2.5 pr-8 font-mono text-[12px] outline-none placeholder:font-sans placeholder:text-muted-foreground"
          />
          {spec.isSecret && (
            <button
              type="button"
              onClick={() => setRevealedApiKeys((prev) => ({ ...prev, [spec.key]: !prev[spec.key] }))}
              aria-label={revealed ? `Hide ${spec.name}` : `Show ${spec.name}`}
              className="absolute right-2 top-1/2 -translate-y-1/2 text-muted-foreground hover:text-foreground cursor-pointer"
            >
              {revealed ? <EyeOffIcon className="size-3.5" /> : <EyeIcon className="size-3.5" />}
            </button>
          )}
        </div>
        <button
          type="button"
          disabled={!draft.trim() || isBusy || !onSaveProviders}
          onClick={() => void handleSaveApiKey(spec)}
          className={cn(btn, 'glass-chosen shrink-0')}
        >
          {isBusy ? <Loader2Icon className="size-3.5 animate-spin" /> : 'Save'}
        </button>
        {configured && (
          <button
            type="button"
            disabled={isBusy || !onSaveProviders}
            onClick={() => void handleSaveApiKey(spec, '')}
            className={cn(btn, 'px-2 text-muted-foreground hover:bg-destructive/15 hover:text-destructive')}
          >
            Clear
          </button>
        )}
      </div>
    );
  };

  return (
    <div
      onClick={onClose}
      className="fixed inset-0 z-50 flex items-end justify-center bg-black/60 backdrop-blur-sm sm:items-center sm:p-4"
    >
      <div
        role="dialog"
        aria-modal="true"
        aria-label="AI Settings"
        onClick={(e) => e.stopPropagation()}
        className="glass-panel flex max-h-[92dvh] w-full flex-col overflow-hidden rounded-t-[8px] bg-background text-foreground sm:max-w-lg sm:rounded-[8px]"
      >
        {/* Header */}
        <div className="flex items-center justify-between gap-3 px-4 pt-4 pb-2">
          <div className="min-w-0">
            <h2 className="text-[15px] font-medium">AI & Copilot Settings</h2>
            <p className="text-[12px] text-muted-foreground">Configure providers, behavior settings, and runtime secrets.</p>
          </div>
          <button
            type="button"
            aria-label="Close"
            onClick={onClose}
            className={cn(btn, 'size-9 shrink-0 px-0 text-muted-foreground hover:bg-accent')}
          >
            <XIcon className="size-4.5" />
          </button>
        </div>

        {/* Tab Navigation */}
        <div className="flex border-b border-border/50 px-4" role="tablist">
          <button
            type="button"
            role="tab"
            aria-selected={activeTab === 'providers'}
            onClick={() => setActiveTab('providers')}
            className={cn(
              'relative flex items-center gap-1.5 border-b-2 py-2.5 text-[13px] font-medium transition-colors cursor-pointer',
              activeTab === 'providers'
                ? 'border-primary text-foreground'
                : 'border-transparent text-muted-foreground hover:text-foreground'
            )}
          >
            <CpuIcon className="size-3.5" />
            <span>Providers</span>
            {totalConnected > 0 && (
              <span className="rounded-full bg-emerald-500/10 px-1.5 py-0.5 text-[10.5px] font-mono text-emerald-500">
                {totalConnected}
              </span>
            )}
          </button>

          <button
            type="button"
            role="tab"
            aria-selected={activeTab === 'settings'}
            onClick={() => setActiveTab('settings')}
            className={cn(
              'relative ml-5 flex items-center gap-1.5 border-b-2 py-2.5 text-[13px] font-medium transition-colors cursor-pointer',
              activeTab === 'settings'
                ? 'border-primary text-foreground'
                : 'border-transparent text-muted-foreground hover:text-foreground'
            )}
          >
            <SlidersHorizontalIcon className="size-3.5" />
            <span>Settings</span>
          </button>

          <button
            type="button"
            role="tab"
            aria-selected={activeTab === 'secrets'}
            onClick={() => setActiveTab('secrets')}
            className={cn(
              'relative ml-5 flex items-center gap-1.5 border-b-2 py-2.5 text-[13px] font-medium transition-colors cursor-pointer',
              activeTab === 'secrets'
                ? 'border-primary text-foreground'
                : 'border-transparent text-muted-foreground hover:text-foreground'
            )}
          >
            <KeyRoundIcon className="size-3.5" />
            <span>Secrets</span>
            {secrets.length > 0 && (
              <span className="rounded-full bg-primary/10 px-1.5 py-0.5 text-[10.5px] font-mono text-primary">
                {secrets.length}
              </span>
            )}
          </button>
        </div>

        <div className="min-h-0 flex-1 overflow-y-auto px-4 py-4 [scrollbar-width:thin]">
          {/* TAB 1: PROVIDERS (OAuth Sign-in + API Keys unified) */}
          {activeTab === 'providers' && (
            <div className="flex flex-col gap-4">
              {oauthError && (
                <div role="alert" className="glass-control flex items-start justify-between gap-2 rounded-[6px] border border-destructive/30 bg-destructive/10 p-3 text-[12.5px] text-destructive">
                  <div className="min-w-0 flex-1 space-y-1">
                    <p className="font-medium break-words">{oauthError}</p>
                    {/interactive prompts|terminal UI|secret input/i.test(oauthError) && (
                      <p className="text-[11.5px] text-muted-foreground">
                        Sign in from the server terminal (<code className="font-mono">docker exec -it -e HOME=/data/omp/home -e PI_CODING_AGENT_DIR=/data/omp/agent panel omp</code> → <code className="font-mono">/login</code>), or add an API key right below.
                      </p>
                    )}
                  </div>
                  {onClearOAuthError && (
                    <button
                      type="button"
                      onClick={onClearOAuthError}
                      aria-label="Dismiss sign-in error"
                      className="rounded p-1 text-current/70 hover:bg-white/10 hover:text-current cursor-pointer"
                    >
                      <XIcon className="size-3.5" />
                    </button>
                  )}
                </div>
              )}

              {oauthPrompt && (oauthPrompt.id || oauthPrompt.url || oauthPrompt.launchUrl || oauthPrompt.title || oauthPrompt.instructions) && (
                <form onSubmit={submitCode} className="glass-control flex flex-col gap-2 rounded-[6px] p-3">
                  <p className="whitespace-pre-line text-[13px] font-medium">{oauthPrompt.title || 'Finish signing in'}</p>
                  {oauthPrompt.instructions && <p className="text-[12px] text-muted-foreground">{oauthPrompt.instructions}</p>}
                  {(oauthPrompt.url || oauthPrompt.launchUrl) && (
                    <a
                      href={oauthPrompt.url || oauthPrompt.launchUrl}
                      target="_blank"
                      rel="noopener noreferrer"
                      className="inline-flex items-center gap-1.5 text-[12.5px] underline underline-offset-2"
                    >
                      Open the sign-in page <ExternalLinkIcon className="size-3.5" />
                    </a>
                  )}
                  {oauthPrompt.id && (
                    <div className="flex gap-2">
                      <input
                        type={oauthPrompt.secret ? 'password' : 'text'}
                        autoComplete="off"
                        spellCheck={false}
                        value={code}
                        onChange={(e) => setCode(e.target.value)}
                        placeholder={oauthPrompt.placeholder || 'Paste the code or redirect URL'}
                        className="h-9 min-w-0 flex-1 rounded-[4px] bg-background/60 px-2.5 text-[13px] outline-none placeholder:text-muted-foreground"
                      />
                      <button type="submit" disabled={!code.trim() || busy === 'code'} className={cn(btn, 'glass-chosen')}>
                        {busy === 'code' ? <Loader2Icon className="size-3.5 animate-spin" /> : 'Submit'}
                      </button>
                    </div>
                  )}
                </form>
              )}

              <label className="flex h-9 items-center gap-2 rounded-[4px] bg-accent/50 px-2.5 text-[13px] text-muted-foreground focus-within:bg-accent">
                <SearchIcon className="size-3.5 shrink-0" />
                <input
                  value={query}
                  onChange={(e) => setQuery(e.target.value)}
                  placeholder="Search providers or endpoints…"
                  className="min-w-0 flex-1 bg-transparent text-foreground outline-none placeholder:text-muted-foreground"
                />
              </label>

              {connected.length > 0 && (
                <section>
                  <h3 className="mb-1.5 text-[11.5px] font-medium text-muted-foreground">Connected · {connected.length}</h3>
                  <ul className="flex flex-col gap-1.5">
                    {connected.map((item) => {
                      const oauthConnected = Boolean(item.oauth?.authenticated);
                      const keyConfigured = Boolean(item.apiStatus?.configured);
                      const isExpanded = expandedKeyId === item.id;

                      return (
                        <li key={item.id} className="glass-control rounded-[6px] px-3 py-2">
                          <div className="flex min-h-8 items-center justify-between gap-2">
                            <div className="flex min-w-0 flex-1 items-center gap-2.5">
                              <span className="size-1.5 shrink-0 rounded-full bg-emerald-400" aria-hidden />
                              <div className="min-w-0 flex-1">
                                <p className="truncate text-[13px] font-medium">{item.name}</p>
                                <div className="flex flex-wrap items-center gap-1.5">
                                  {oauthConnected && (
                                    <span className="rounded bg-emerald-500/10 px-1.5 py-px font-mono text-[10px] text-emerald-400">
                                      Signed in
                                    </span>
                                  )}
                                  {keyConfigured && (
                                    <span className="truncate font-mono text-[11px] text-muted-foreground">
                                      {item.apiStatus?.maskedKey || item.apiStatus?.host || 'Configured'}
                                    </span>
                                  )}
                                </div>
                              </div>
                            </div>

                            <div className="flex shrink-0 items-center gap-1">
                              {item.apiSpec && (
                                <button
                                  type="button"
                                  onClick={() => setExpandedKeyId(isExpanded ? null : item.id)}
                                  className={cn(btn, 'h-7 px-2 text-[11.5px] text-muted-foreground hover:bg-accent hover:text-foreground')}
                                >
                                  <KeyRoundIcon className="size-3" />
                                  <span>{isExpanded ? 'Close' : item.apiSpec.actionLabel ? 'Edit URL' : 'Edit key'}</span>
                                </button>
                              )}
                              {item.oauth && (
                                <button
                                  type="button"
                                  disabled={busy === item.id}
                                  onClick={() => {
                                    setBusy(item.id);
                                    onStartOAuth(item.id);
                                  }}
                                  className={cn(btn, 'glass-chosen h-7 px-2.5 text-[11.5px]')}
                                  title={oauthConnected ? 'Connect another account for quota pooling' : 'Sign in with OAuth'}
                                >
                                  {busy === item.id ? (
                                    <Loader2Icon className="size-3 animate-spin" />
                                  ) : oauthConnected ? (
                                    'Add account'
                                  ) : (
                                    'Sign in'
                                  )}
                                </button>
                              )}
                              {oauthConnected && (
                                <button
                                  type="button"
                                  disabled={busy === item.id}
                                  onClick={async () => {
                                    setBusy(item.id);
                                    await onRemoveProvider(item.id);
                                    setBusy(null);
                                  }}
                                  className={cn(btn, 'h-7 px-2 text-[11.5px] text-muted-foreground hover:bg-destructive/15 hover:text-destructive')}
                                >
                                  Disconnect
                                </button>
                              )}
                            </div>
                          </div>
                          {renderInlineKeyEditor(item)}
                        </li>
                      );
                    })}
                  </ul>
                </section>
              )}

              <section>
                <h3 className="mb-1.5 text-[11.5px] font-medium text-muted-foreground">Available providers</h3>
                {available.length === 0 ? (
                  <p className="py-6 text-center text-[12.5px] text-muted-foreground">No matching providers.</p>
                ) : (
                  <ul className="flex flex-col gap-1">
                    {available.map((item) => {
                      const isExpanded = expandedKeyId === item.id;
                      return (
                        <li
                          key={item.id}
                          className={cn(
                            'rounded-[6px] px-3 py-1.5 transition-colors',
                            isExpanded ? 'glass-control py-2' : 'hover:bg-accent/40'
                          )}
                        >
                          <div className="flex min-h-8 items-center justify-between gap-2">
                            <p className="min-w-0 flex-1 truncate text-[13px]">{item.name}</p>
                            <div className="flex shrink-0 items-center gap-1.5">
                              {item.apiSpec && (
                                <button
                                  type="button"
                                  onClick={() => setExpandedKeyId(isExpanded ? null : item.id)}
                                  className={cn(
                                    btn,
                                    'h-7 px-2.5 text-[11.5px]',
                                    isExpanded
                                      ? 'bg-accent text-foreground'
                                      : 'glass-held text-muted-foreground hover:text-foreground'
                                  )}
                                >
                                  <KeyRoundIcon className="size-3" />
                                  <span>{item.apiSpec.actionLabel || 'API Key'}</span>
                                </button>
                              )}
                              {item.oauth && (
                                <button
                                  type="button"
                                  disabled={busy === item.id}
                                  onClick={() => {
                                    setBusy(item.id);
                                    onStartOAuth(item.id);
                                  }}
                                  className={cn(btn, 'glass-chosen h-7 px-2.5 text-[11.5px]')}
                                >
                                  {busy === item.id ? (
                                    <Loader2Icon className="size-3 animate-spin" />
                                  ) : (
                                    <>
                                      <LogInIcon className="size-3" />
                                      <span>Sign in</span>
                                    </>
                                  )}
                                </button>
                              )}
                            </div>
                          </div>
                          {renderInlineKeyEditor(item)}
                        </li>
                      );
                    })}
                  </ul>
                )}
              </section>
            </div>
          )}

          {/* TAB 2: SETTINGS (Busy Queue Mode + Engine Toggles) */}
          {activeTab === 'settings' && (
            <div className="flex flex-col gap-4">
              <section className="flex flex-col gap-2">
                <div>
                  <h3 className="text-[12.5px] font-medium text-foreground">While agent is running</h3>
                  <p className="text-[11.5px] text-muted-foreground">
                    Choose what happens automatically when you send a message mid-turn. No per-message toggle needed in chat.
                  </p>
                </div>

                <div role="radiogroup" aria-label="Busy send behavior" className="grid gap-2 sm:grid-cols-2">
                  {[
                    {
                      value: 'steer' as const,
                      title: 'Steer',
                      description: 'Interrupt after the current tool step and redirect immediately.',
                    },
                    {
                      value: 'followUp' as const,
                      title: 'Follow-up',
                      description: 'Wait for the current turn to finish, then run your message next.',
                    },
                  ].map((opt) => {
                    const selected = busyMode === opt.value;
                    return (
                      <button
                        key={opt.value}
                        type="button"
                        role="radio"
                        aria-checked={selected}
                        onClick={() => void onBusyModeChange?.(opt.value)}
                        className={cn(
                          'flex flex-col gap-1 rounded-[6px] border p-3 text-left transition-colors cursor-pointer',
                          selected
                            ? 'glass-chosen border-primary/50 text-foreground'
                            : 'glass-control border-border/50 text-muted-foreground hover:text-foreground'
                        )}
                      >
                        <div className="flex items-center justify-between gap-2">
                          <span className="text-[13px] font-medium text-foreground">{opt.title}</span>
                          <span
                            className={cn(
                              'size-3.5 rounded-full border flex items-center justify-center',
                              selected ? 'border-primary bg-primary/20' : 'border-muted-foreground/40'
                            )}
                          >
                            {selected && <span className="size-1.5 rounded-full bg-primary" />}
                          </span>
                        </div>
                        <p className="text-[11.5px] leading-snug text-muted-foreground">{opt.description}</p>
                      </button>
                    );
                  })}
                </div>
              </section>

              {engineSettings && onSetEngineSetting && (
                <section className="flex flex-col gap-2">
                  <h3 className="text-[12.5px] font-medium text-foreground">Engine behavior</h3>
                  <div className="flex flex-col gap-1.5">
                    <SettingToggleRow
                      label="Fast Mode"
                      description="Prefer lower-latency inference when supported by the selected model."
                      checked={engineSettings.fastMode}
                      disabled={busy === 'setting-fast_mode'}
                      onToggle={async (next) => {
                        setBusy('setting-fast_mode');
                        await onSetEngineSetting('fast_mode', next);
                        setBusy(null);
                      }}
                    />
                    <SettingToggleRow
                      label="Auto-Compaction"
                      description="Automatically summarize older messages before exceeding the context limit."
                      checked={engineSettings.autoCompaction}
                      disabled={busy === 'setting-auto_compaction'}
                      onToggle={async (next) => {
                        setBusy('setting-auto_compaction');
                        await onSetEngineSetting('auto_compaction', next);
                        setBusy(null);
                      }}
                    />
                    <SettingToggleRow
                      label="Auto-Retry"
                      description="Automatically retry transient provider or rate-limit failures."
                      checked={engineSettings.autoRetry}
                      disabled={busy === 'setting-auto_retry'}
                      onToggle={async (next) => {
                        setBusy('setting-auto_retry');
                        await onSetEngineSetting('auto_retry', next);
                        setBusy(null);
                      }}
                    />
                  </div>
                </section>
              )}
            </div>
          )}

          {/* TAB 3: SECRETS */}
          {activeTab === 'secrets' && (
            <div className="flex flex-col gap-4">
              <form onSubmit={handleAddSecret} className="glass-control flex flex-col gap-2.5 rounded-[6px] p-3">
                <h3 className="text-[12px] font-medium text-foreground">Add Secret or Variable</h3>
                <div className="flex flex-col gap-2 sm:flex-row">
                  <div className="min-w-0 flex-1">
                    <input
                      type="text"
                      spellCheck={false}
                      autoCapitalize="characters"
                      value={newKey}
                      onChange={(e) => setNewKey(e.target.value.toUpperCase())}
                      placeholder="NAME (e.g. DB_PASSWORD)"
                      className="h-9 w-full rounded-[4px] bg-background/60 px-2.5 font-mono text-[12.5px] outline-none placeholder:font-sans placeholder:text-muted-foreground"
                    />
                  </div>
                  <div className="relative min-w-0 flex-1">
                    <input
                      type={showNewVal ? 'text' : 'password'}
                      spellCheck={false}
                      value={newVal}
                      onChange={(e) => setNewVal(e.target.value)}
                      placeholder="Secret Value"
                      className="h-9 w-full rounded-[4px] bg-background/60 pl-2.5 pr-8 text-[12.5px] outline-none placeholder:text-muted-foreground"
                    />
                    <button
                      type="button"
                      onClick={() => setShowNewVal(!showNewVal)}
                      className="absolute right-2.5 top-1/2 -translate-y-1/2 text-muted-foreground hover:text-foreground transition-colors cursor-pointer"
                      aria-label={showNewVal ? 'Hide secret' : 'Show secret'}
                    >
                      {showNewVal ? <EyeOffIcon className="size-4" /> : <EyeIcon className="size-4" />}
                    </button>
                  </div>
                </div>
                <div className="flex justify-end">
                  <button
                    type="submit"
                    disabled={!newKey.trim() || !newVal.trim() || busy === 'add-secret'}
                    className={cn(btn, 'glass-chosen')}
                  >
                    {busy === 'add-secret' ? (
                      <Loader2Icon className="size-3.5 animate-spin" />
                    ) : (
                      <>
                        <PlusIcon className="size-3.5" />
                        <span>Add Secret</span>
                      </>
                    )}
                  </button>
                </div>
              </form>

              <section>
                <div className="mb-2 flex items-center justify-between">
                  <h3 className="text-[11.5px] font-medium text-muted-foreground">Configured Secrets · {secrets.length}</h3>
                  {loadingSecrets && <Loader2Icon className="size-3 animate-spin text-muted-foreground" />}
                </div>

                {secrets.length === 0 ? (
                  <div className="glass-control rounded-[6px] p-6 text-center text-[12.5px] text-muted-foreground">
                    No secrets configured yet. Add database credentials, API tokens, or custom environment variables
                    for the AI to use safely.
                  </div>
                ) : (
                  <ul className="flex flex-col gap-1.5">
                    {secrets.map((sec) => {
                      const isRevealed = !!revealedSecrets[sec.name];
                      const isBusy = busy === `del-${sec.name}`;
                      const isCopied = copiedKey === sec.name;

                      return (
                        <li
                          key={sec.name}
                          className="glass-control flex min-h-12 items-center gap-2.5 rounded-[6px] px-3 py-2"
                        >
                          <div className="min-w-0 flex-1">
                            <span className="font-mono text-[12px] font-medium text-foreground">{sec.name}</span>
                            <p className="truncate font-mono text-[11px] text-muted-foreground">
                              {isRevealed ? sec.value : sec.masked || '••••••••'}
                            </p>
                          </div>

                          <div className="flex items-center gap-1 shrink-0">
                            <button
                              type="button"
                              onClick={() => toggleReveal(sec.name)}
                              title={isRevealed ? 'Mask secret' : 'Reveal secret'}
                              aria-label={isRevealed ? 'Mask secret' : 'Reveal secret'}
                              className="inline-flex size-8 shrink-0 items-center justify-center rounded-[4px] text-muted-foreground hover:bg-accent hover:text-foreground transition-colors cursor-pointer"
                            >
                              {isRevealed ? <EyeOffIcon className="size-4" /> : <EyeIcon className="size-4" />}
                            </button>

                            <button
                              type="button"
                              onClick={() => handleCopySecret(sec.name, sec.value)}
                              title="Copy secret value"
                              aria-label="Copy secret value"
                              className="inline-flex size-8 shrink-0 items-center justify-center rounded-[4px] text-muted-foreground hover:bg-accent hover:text-foreground transition-colors cursor-pointer"
                            >
                              {isCopied ? (
                                <CheckIcon className="size-4 text-emerald-400" />
                              ) : (
                                <CopyIcon className="size-4" />
                              )}
                            </button>

                            <button
                              type="button"
                              disabled={isBusy}
                              onClick={() => handleDeleteSecret(sec.name)}
                              title="Delete secret"
                              aria-label="Delete secret"
                              className="inline-flex size-8 shrink-0 items-center justify-center rounded-[4px] text-muted-foreground hover:bg-destructive/15 hover:text-destructive transition-colors disabled:opacity-50 cursor-pointer"
                            >
                              {isBusy ? (
                                <Loader2Icon className="size-4 animate-spin" />
                              ) : (
                                <Trash2Icon className="size-4" />
                              )}
                            </button>
                          </div>
                        </li>
                      );
                    })}
                  </ul>
                )}
              </section>
            </div>
          )}
        </div>
      </div>
    </div>
  );
};
