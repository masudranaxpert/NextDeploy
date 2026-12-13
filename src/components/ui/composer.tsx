import * as React from "react"
import { ArrowUp, ChevronDown, Check, FileText, Square } from "lucide-react"

import { cn } from "@/lib/utils"
import { Button } from "@/components/ui/button"

export interface SlashCommandItem {
  name: string
  description?: string
  hint?: string
  source?: string
  /** An action the host performs when chosen, rather than text inserted into the prompt. */
  action?: boolean
  subcommands?: Array<{
    name: string
    description?: string
    usage?: string
  }>
}

function Composer({
  value,
  onValueChange,
  onSubmit,
  onStop,
  running = false,
  disabled = false,
  placeholder = "Keep going, or change direction…",
  textareaProps,
  leading,
  tags,
  above,
  canSubmit,
  onBackspaceAtStart,
  sendLabel = "Send",
  stopLabel = "Stop",
  slashCommands = [],
  slashActions = [],
  onSlashAction,
  mentionFiles = [],
  onMention,
  className,
  ...props
}: Omit<React.ComponentProps<"div">, "onSubmit"> & {
  value: string
  onValueChange: (value: string) => void
  onSubmit?: (value: string) => void
  onStop?: () => void
  running?: boolean
  disabled?: boolean
  placeholder?: string
  textareaProps?: Pick<React.ComponentProps<"textarea">, "id" | "aria-label" | "aria-labelledby" | "aria-describedby">
  leading?: React.ReactNode
  tags?: React.ReactNode
  above?: React.ReactNode
  canSubmit?: boolean
  onBackspaceAtStart?: () => boolean
  sendLabel?: string
  stopLabel?: string
  slashCommands?: SlashCommandItem[]
  slashActions?: SlashCommandItem[]
  onSlashAction?: (cmd: SlashCommandItem) => void
  /** Paths offered after typing @ (relative to the agent's working directory). */
  mentionFiles?: string[]
  onMention?: (path: string) => void
}) {
  const textarea = React.useRef<HTMLTextAreaElement>(null)
  const listRef = React.useRef<HTMLDivElement>(null)
  const mentionListRef = React.useRef<HTMLDivElement>(null)
  const ready = !disabled && (canSubmit ?? value.trim().length > 0)

  // Slash commands autocomplete state
  const [slashIndex, setSlashIndex] = React.useState(0)
  const [slashOpen, setSlashOpen] = React.useState(false)

  // @file mentions: the word under the caret starting with @
  const [caret, setCaret] = React.useState(0)
  const [mentionIndex, setMentionIndex] = React.useState(0)
  const [mentionDismissed, setMentionDismissed] = React.useState<string | null>(null)
  const mention = React.useMemo(() => {
    if (!onMention) return null
    const m = /(^|\s)@([^\s@]*)$/.exec(value.slice(0, caret))
    return m ? { query: m[2], start: caret - m[2].length - 1 } : null
  }, [value, caret, onMention])
  const mentionItems = React.useMemo(() => {
    if (!mention) return []
    const q = mention.query.toLowerCase()
    const scored: Array<[number, string]> = []
    for (const path of mentionFiles) {
      const lower = path.toLowerCase()
      const name = lower.slice(lower.lastIndexOf("/") + 1)
      let score = -1
      if (!q) score = 3
      else if (name.startsWith(q)) score = 0
      else if (name.includes(q)) score = 1
      else if (lower.includes(q)) score = 2
      if (score >= 0) scored.push([score, path])
      if (!q && scored.length >= 40) break
    }
    scored.sort((a, b) => a[0] - b[0] || a[1].length - b[1].length)
    return scored.slice(0, 40).map(([, p]) => p)
  }, [mention, mentionFiles])
  const mentionOpen = !!mention && mentionItems.length > 0 && mentionDismissed !== `${mention.start}`

  React.useEffect(() => setMentionIndex(0), [mention?.query])

  React.useEffect(() => {
    if (!mentionOpen || !mentionListRef.current) return
    const activeEl = mentionListRef.current.querySelector<HTMLElement>(
      `[data-mention-idx="${mentionIndex}"]`
    )
    activeEl?.scrollIntoView({ block: "nearest" })
  }, [mentionIndex, mentionOpen])

  const applyMention = (path: string) => {
    if (!mention) return
    const el = textarea.current
    const before = value.slice(0, mention.start)
    const after = value.slice(caret)
    onValueChange(before + after)
    onMention?.(path)
    setMentionDismissed(null)
    requestAnimationFrame(() => {
      el?.focus()
      el?.setSelectionRange(before.length, before.length)
      setCaret(before.length)
    })
  }

  // Detect slash command at start or active word
  const isSlashActive = value.startsWith("/")
  const slashQuery = isSlashActive ? value.slice(1).trim().toLowerCase() : null
  const filteredCommands = React.useMemo(() => {
    if (slashQuery === null) return []
    const group = (c: SlashCommandItem) => (c.action ? 0 : 1)
    // "/security plan" style subcommands only appear once the parent and a space are typed.
    const all = [...slashActions, ...slashCommands]
    const base = /\S\s/.test(value.slice(1)) ? all : all.filter((c) => !c.name.includes(" "))
    const list =
      slashQuery === ""
        ? base
        : base.filter(
      (cmd) =>
        cmd.name.toLowerCase().includes(slashQuery) ||
        (cmd.description && cmd.description.toLowerCase().includes(slashQuery)) ||
        (cmd.hint && cmd.hint.toLowerCase().includes(slashQuery))
    )
    // Commands first, then skills; order inside a group is omp's own.
    return [...list].sort((a, b) => group(a) - group(b))
  }, [slashQuery, value, slashCommands, slashActions])

  React.useEffect(() => {
    if (slashQuery !== null && filteredCommands.length > 0) {
      setSlashOpen(true)
      setSlashIndex(0)
    } else {
      setSlashOpen(false)
    }
  }, [slashQuery, filteredCommands.length])

  React.useEffect(() => {
    if (slashOpen && listRef.current) {
      const activeEl = listRef.current.querySelector<HTMLElement>(`[data-slash-idx="${slashIndex}"]`)
      if (activeEl) {
        activeEl.scrollIntoView({ block: "nearest" })
      }
    }
  }, [slashIndex, slashOpen])

  const resize = React.useCallback(() => {
    const el = textarea.current
    if (!el) return
    el.style.height = "auto"
    el.style.height = `${el.scrollHeight}px`
  }, [])

  React.useLayoutEffect(resize, [value, resize])

  React.useLayoutEffect(() => {
    const el = textarea.current
    if (!el || typeof ResizeObserver === "undefined") return
    let width = -1
    const observer = new ResizeObserver(([entry]) => {
      if (entry.contentRect.width === width) return
      width = entry.contentRect.width
      resize()
    })
    observer.observe(el)
    return () => observer.disconnect()
  }, [resize])

  const submit = () => {
    if (!ready || disabled) return
    setSlashOpen(false)
    onSubmit?.(value)
  }

  const applySlashCommand = (cmd: SlashCommandItem) => {
    if (cmd.action) {
      onValueChange("")
      setSlashOpen(false)
      onSlashAction?.(cmd)
      return
    }
    onValueChange(`/${cmd.name} `)
    setSlashOpen(false)
    textarea.current?.focus()
  }

  return (
    <div
      data-slot="composer"
      className={cn(
        "group/composer relative rounded-xl bg-card py-2 pr-1 pl-2 transition-colors focus-within:border-ring/60",
        className
      )}
      {...props}
    >
      {mentionOpen && (
        <div
          data-slot="mention-menu"
          className="absolute bottom-full left-0 z-50 mb-2 w-full max-w-[560px] overflow-hidden rounded-lg border border-white/[0.12] bg-[#0c0d0e] p-1.5 shadow-2xl animate-in fade-in-0 zoom-in-95 duration-100"
        >
          <p className="px-2.5 pt-1 pb-1 text-[10px] font-semibold tracking-wider text-zinc-500 uppercase">Files in this directory</p>
          <div ref={mentionListRef} className="scrollbar-thin flex max-h-64 flex-col gap-0.5 overflow-x-hidden overflow-y-auto" role="listbox">
            {mentionItems.map((path, i) => {
              const slash = path.lastIndexOf("/")
              return (
                <button
                  key={path}
                  type="button"
                  role="option"
                  data-mention-idx={i}
                  aria-selected={i === mentionIndex}
                  onMouseDown={(e) => e.preventDefault()}
                  onClick={() => applyMention(path)}
                  className={cn(
                    "flex min-h-10 w-full items-center gap-2 rounded-md px-2.5 py-1.5 text-left text-[13px] outline-none transition-colors",
                    i === mentionIndex ? "bg-orange-500/20 text-orange-200" : "text-zinc-300 hover:bg-white/[0.04]"
                  )}
                >
                  <FileText className="size-3.5 shrink-0 text-zinc-500" />
                  <span className="min-w-0 truncate">
                    <span className="font-medium">{path.slice(slash + 1)}</span>
                    {slash >= 0 && <span className="ml-2 text-[11.5px] text-zinc-500">{path.slice(0, slash)}</span>}
                  </span>
                </button>
              )
            })}
          </div>
        </div>
      )}

      {/* Slash command popover floating above composer */}
      {slashOpen && filteredCommands.length > 0 && (
        <div
          data-slot="slash-menu"
          className="absolute bottom-full left-0 mb-2 w-full max-w-[560px] overflow-hidden rounded-lg border border-white/[0.12] bg-[#0c0d0e] p-1.5 shadow-2xl z-50 animate-in fade-in-0 zoom-in-95 duration-100"
        >
          <div className="flex items-center justify-between px-2.5 py-1 text-[10px] font-semibold uppercase tracking-wider text-zinc-500 border-b border-white/[0.04] mb-1">
            <span>Skills & commands</span>
            <span className="font-mono text-[9px] text-zinc-600">Tab or ↵ to select</span>
          </div>
          <div ref={listRef} className="max-h-64 overflow-y-auto overflow-x-hidden [scrollbar-width:thin] flex flex-col gap-0.5">
            {filteredCommands.map((cmd, i) => (
              <React.Fragment key={cmd.name}>
              {(i === 0 || !!filteredCommands[i - 1].action !== !!cmd.action) && (
                <p className="px-2.5 pt-1 pb-0.5 text-[10px] font-semibold tracking-wider text-zinc-500 uppercase">
                  {cmd.action ? "Actions" : "Skills"}
                </p>
              )}
              <button
                type="button"
                data-slash-idx={i}
                onMouseDown={(e) => e.preventDefault()}
                onClick={() => applySlashCommand(cmd)}
                className={cn(
                  "flex w-full cursor-pointer items-start justify-between gap-2 rounded-md px-2.5 py-1.5 min-h-9 text-left text-xs transition-colors outline-none",
                  i === slashIndex ? "bg-orange-500/20 text-orange-200 font-medium" : "text-zinc-300 hover:bg-white/[0.04]"
                )}
              >
                <div className="flex min-w-0 flex-1 flex-col">
                  <div className="flex items-center gap-2 min-w-0">
                    <span className="truncate font-mono text-[12.5px] font-semibold text-orange-400">{cmd.action ? cmd.name : `/${cmd.name}`}</span>
                    {cmd.hint && cmd.hint !== "arguments" && (
                      <span className="font-mono text-[10px] text-zinc-400 bg-white/[0.04] border border-white/[0.08] px-1.5 py-0.5 rounded shrink-0 max-w-[40%] truncate">
                        {cmd.hint}
                      </span>
                    )}
                  </div>
                  {cmd.description && (
                    <span className="line-clamp-1 text-[11px] leading-snug text-zinc-400">{cmd.description}</span>
                  )}
                </div>
                {cmd.source && (
                  <span className="text-[9px] font-mono uppercase tracking-wider text-zinc-500 shrink-0 self-start pt-0.5">
                    {cmd.source}
                  </span>
                )}
              </button>
              </React.Fragment>
            ))}
          </div>
        </div>
      )}

      {above && <div className="flex max-w-full flex-wrap gap-1.5 px-1 pt-0.5 pb-2">{above}</div>}

      <div className="flex flex-wrap items-end gap-1">
        {leading}
        {tags}
        <div className={cn("flex min-w-48 flex-1 items-end gap-1", Boolean(tags) && "ml-1.5", !leading && !tags && "pl-1.5")}>
          <textarea
            {...textareaProps}
            ref={textarea}
            rows={1}
            disabled={disabled}
            value={value}
            placeholder={placeholder}
            onChange={(event) => {
              onValueChange(event.target.value)
              setCaret(event.target.selectionStart ?? event.target.value.length)
            }}
            onSelect={(event) => setCaret(event.currentTarget.selectionStart ?? 0)}
            onKeyDown={(event) => {
              if (event.nativeEvent.isComposing || event.keyCode === 229) return

              if (mentionOpen) {
                if (event.key === "ArrowDown") {
                  event.preventDefault()
                  setMentionIndex((i) => (i + 1) % mentionItems.length)
                  return
                }
                if (event.key === "ArrowUp") {
                  event.preventDefault()
                  setMentionIndex((i) => (i - 1 + mentionItems.length) % mentionItems.length)
                  return
                }
                if (event.key === "Enter" || event.key === "Tab") {
                  event.preventDefault()
                  applyMention(mentionItems[mentionIndex])
                  return
                }
                if (event.key === "Escape") {
                  event.preventDefault()
                  if (mention) setMentionDismissed(`${mention.start}`)
                  return
                }
              }

              if (slashOpen && filteredCommands.length > 0) {
                if (event.key === "ArrowDown") {
                  event.preventDefault()
                  setSlashIndex((prev) => (prev + 1) % filteredCommands.length)
                  return
                }
                if (event.key === "ArrowUp") {
                  event.preventDefault()
                  setSlashIndex((prev) => (prev - 1 + filteredCommands.length) % filteredCommands.length)
                  return
                }
                if (event.key === "Enter" || event.key === "Tab") {
                  event.preventDefault()
                  applySlashCommand(filteredCommands[slashIndex])
                  return
                }
                if (event.key === "Escape") {
                  event.preventDefault()
                  setSlashOpen(false)
                  return
                }
              }

              if (
                event.key === "Backspace" &&
                event.currentTarget.selectionStart === 0 &&
                event.currentTarget.selectionEnd === 0 &&
                onBackspaceAtStart?.()
              ) {
                event.preventDefault()
                return
              }

              if (event.key === "Enter" && !event.shiftKey) {
                event.preventDefault()
                submit()
              }
            }}
            className={cn(
              "scrollbar-thin max-h-50 min-w-0 flex-1 resize-none bg-transparent py-1 text-left text-[15px] leading-6 md:text-sm text-foreground outline-none placeholder:overflow-hidden placeholder:text-ellipsis placeholder:whitespace-nowrap placeholder:text-muted-foreground disabled:cursor-not-allowed disabled:opacity-50"
            )}
          />
          {running && (
            <Button
              variant="destructive"
              size="icon"
              aria-label={stopLabel}
              title={stopLabel}
              onClick={onStop}
              className="shrink-0 rounded-md cursor-pointer"
            >
              <Square className="size-3 fill-current" />
            </Button>
          )}
          {(!running || ready) && (
            <Button
              variant="ghost"
              size="icon"
              aria-label={sendLabel}
              title={sendLabel}
              disabled={!ready}
              onClick={submit}
              className={cn(
                "shrink-0 rounded-md transition-colors",
                ready
                  ? "text-foreground hover:bg-accent cursor-pointer"
                  : "text-muted-foreground/50 hover:bg-transparent disabled:opacity-100"
              )}
            >
              <ArrowUp className="size-4" />
            </Button>
          )}
        </div>
      </div>
    </div>
  )
}

function ComposerFooter({ className, ...props }: React.ComponentProps<"div">) {
  return (
    <div
      data-slot="composer-footer"
      className={cn("mt-1 flex flex-wrap items-center gap-1.5 pr-[9px] pl-2.5 [&>[data-slot=composer-footer-end]]:ml-auto", className)}
      {...props}
    />
  )
}

function ComposerFooterEnd({ className, ...props }: React.ComponentProps<"div">) {
  return <div data-slot="composer-footer-end" className={cn("flex items-center gap-0.5", className)} {...props} />
}

function ComposerPick<T extends string>({
  label,
  value,
  options,
  onValueChange,
  shown,
  align = "end",
  searchable,
}: {
  label: string
  value: T
  options: { value: T; label: string; hint?: string }[]
  onValueChange: (value: T) => void
  shown?: string
  align?: "start" | "end"
  /** Show a filter box; on by default for long lists. */
  searchable?: boolean
}) {
  const [open, setOpen] = React.useState(false)
  const [query, setQuery] = React.useState("")
  const [active, setActive] = React.useState(0)
  const menuRef = React.useRef<HTMLDivElement>(null)
  const triggerRef = React.useRef<HTMLButtonElement>(null)
  const listRef = React.useRef<HTMLDivElement>(null)
  const explained = options.some((option) => option.hint)
  const withSearch = searchable ?? options.length > 8

  // Every word must appear in the name, the provider hint or the id, in any order.
  const filtered = React.useMemo(() => {
    const words = query.toLowerCase().split(/\s+/).filter(Boolean)
    if (words.length === 0) return options
    return options.filter((o) => {
      const text = `${o.label} ${o.hint ?? ""} ${o.value}`.toLowerCase()
      return words.every((w) => text.includes(w))
    })
  }, [options, query])

  React.useEffect(() => {
    if (!open) return
    setQuery("")
    const idx = options.findIndex((o) => o.value === value)
    setActive(idx >= 0 ? idx : 0)
    // Bring the chosen entry into view when the list opens.
    window.requestAnimationFrame(() => {
      listRef.current?.querySelector<HTMLElement>("[data-chosen=true]")?.scrollIntoView({ block: "nearest" })
    })
  }, [open]) // eslint-disable-line react-hooks/exhaustive-deps

  React.useEffect(() => {
    listRef.current?.querySelector<HTMLElement>(`[data-index="${active}"]`)?.scrollIntoView({ block: "nearest" })
  }, [active])

  const choose = (v: T) => {
    onValueChange(v)
    setOpen(false)
  }

  const onSearchKey = (e: React.KeyboardEvent<HTMLInputElement>) => {
    if (e.key === "ArrowDown") {
      e.preventDefault()
      if (filtered.length > 0) setActive((i) => Math.min(i + 1, filtered.length - 1))
    } else if (e.key === "ArrowUp") {
      e.preventDefault()
      if (filtered.length > 0) setActive((i) => Math.max(i - 1, 0))
    } else if (e.key === "Enter") {
      e.preventDefault()
      const pick = filtered[active] ?? filtered[0]
      if (pick) choose(pick.value)
    }
  }

  React.useEffect(() => {
    if (!open) return
    const handleClickOutside = (e: MouseEvent) => {
      if (
        menuRef.current?.contains(e.target as Node) ||
        triggerRef.current?.contains(e.target as Node)
      ) {
        return
      }
      setOpen(false)
    }
    const handleKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") setOpen(false)
    }
    document.addEventListener("mousedown", handleClickOutside)
    document.addEventListener("keydown", handleKeyDown)
    return () => {
      document.removeEventListener("mousedown", handleClickOutside)
      document.removeEventListener("keydown", handleKeyDown)
    }
  }, [open])

  const selectedOption = options.find((o) => o.value === value)

  return (
    <div className="relative inline-block">
      <button
        ref={triggerRef}
        type="button"
        aria-label={label}
        aria-expanded={open}
        onClick={() => setOpen((prev) => !prev)}
        className={cn(
          "glass-held flex h-6 items-center gap-1 rounded-sm px-1.5 text-[12px] text-muted-foreground transition-colors outline-none hover:text-foreground focus-visible:text-foreground",
          open && "text-foreground"
        )}
      >
        <span className="max-w-40 truncate">{shown ?? selectedOption?.label ?? value}</span>
        <ChevronDown className="size-3 opacity-60" />
      </button>

      {open && (
        <div
          ref={menuRef}
          data-slot="composer-pick-menu"
          className={cn(
            "glass-panel absolute bottom-full mb-1.5 z-50 rounded-lg p-1 text-popover-foreground shadow-lg ring-1 ring-foreground/10 outline-none animate-in fade-in-0 zoom-in-95",
            align === "start" ? "left-0" : "right-0",
            explained ? "w-72" : "min-w-36"
          )}
        >
          {withSearch ? (
            <div className="border-b border-border/50 mb-0.5 px-1 pb-1">
              <input
                autoFocus
                value={query}
                onChange={(e) => {
                  setQuery(e.target.value)
                  setActive(0)
                }}
                onKeyDown={onSearchKey}
                placeholder={`Search ${label.toLowerCase()}s`}
                aria-label={`Search ${label.toLowerCase()}s`}
                className="h-7 w-full rounded-md bg-transparent px-1.5 text-[12.5px] text-foreground placeholder:text-muted-foreground outline-none"
              />
            </div>
          ) : (
            <div className="px-2 py-1 text-[11px] font-medium text-muted-foreground border-b border-border/50 mb-0.5">
              {label}
            </div>
          )}
          <div ref={listRef} className="flex flex-col gap-0.5 max-h-56 overflow-y-auto [scrollbar-width:thin]">
            {filtered.length === 0 && (
              <div className="px-2 py-2 text-[12px] text-muted-foreground">No match for "{query}"</div>
            )}
            {filtered.map((option, index) => {
              const isSelected = option.value === value
              return (
                <button
                  key={option.value}
                  type="button"
                  data-index={index}
                  data-chosen={isSelected}
                  onClick={() => choose(option.value)}
                  onMouseEnter={() => setActive(index)}
                  className={cn(
                    "flex w-full items-center gap-2 rounded px-2 py-1.5 text-left text-[12.5px] transition-colors outline-none hover:bg-accent focus-visible:bg-accent",
                    isSelected ? "glass-chosen text-foreground font-medium" : "text-foreground/85",
                    withSearch && index === active && "bg-accent"
                  )}
                >
                  <span className="flex size-3.5 shrink-0 items-center justify-center">
                    {isSelected && <Check className="size-3 text-primary" />}
                  </span>
                  {option.hint ? (
                    <span className="flex min-w-0 flex-col gap-0.5">
                      <span>{option.label}</span>
                      <span className="text-[11px] leading-snug whitespace-normal text-muted-foreground">
                        {option.hint}
                      </span>
                    </span>
                  ) : (
                    <span className="truncate">{option.label}</span>
                  )}
                </button>
              )
            })}
          </div>
        </div>
      )}
    </div>
  )
}

export { Composer, ComposerFooter, ComposerFooterEnd, ComposerPick }
