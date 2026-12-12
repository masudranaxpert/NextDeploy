import * as React from "react"
import { CheckIcon, PanelLeftIcon, PlusIcon, SearchIcon, Settings2, Trash2, XIcon } from "lucide-react"
import { cn } from "@/lib/utils"
import { PanelRow } from "@/components/ui/panel"
import type { ChatSession } from "./types"

interface SessionSidebarProps {
  sessions: ChatSession[]
  activeSessionId: string
  viewingSessionId: string
  isProcessing: boolean
  isDrawer: boolean
  sidebarVisible: boolean
  onHideSidebar: () => void
  onSelectSession: (id: string) => void
  onCreateNewChat: () => void
  onDeleteSession: (id: string) => void
  onOpenSettings: () => void
}

export function SessionSidebar({
  sessions,
  activeSessionId,
  viewingSessionId,
  isProcessing,
  isDrawer,
  sidebarVisible,
  onHideSidebar,
  onSelectSession,
  onCreateNewChat,
  onDeleteSession,
  onOpenSettings,
}: SessionSidebarProps) {
  const [finding, setFinding] = React.useState<string | null>(null)
  const [confirmDeleteId, setConfirmDeleteId] = React.useState<string | null>(null)

  const groups = React.useMemo(() => {
    const list = sessions.map((s) => s.group || "Conversations")
    return [...new Set(list)]
  }, [sessions])

  const found = finding?.trim().toLowerCase() ?? ""

  return (
    <aside
      className={cn(
        "w-[216px] shrink-0 flex-col border-r border-border/40 bg-sidebar z-30",
        sidebarVisible ? "md:flex" : "md:hidden",
        isDrawer
          ? "max-md:fixed max-md:inset-y-0 max-md:left-0 max-md:z-40 max-md:flex max-md:w-[272px] max-md:max-w-[85vw] max-md:bg-(--popover)"
          : "max-md:hidden"
      )}
    >
      {/* Header */}
      <div className="flex h-12 shrink-0 items-center gap-[5px] border-b border-border/40 pr-2 pl-[11px]">
        <span className="glass-chosen flex size-5 items-center justify-center rounded-[6px] text-[10px] font-semibold text-primary">
          ND
        </span>
        <span className="truncate text-sm font-medium">ND Sessions</span>
        <button
          type="button"
          aria-label="Hide sessions"
          title="Hide sessions"
          onClick={onHideSidebar}
          className="ml-auto flex size-7 items-center justify-center rounded-sm text-muted-foreground transition-colors outline-none hover:bg-accent hover:text-foreground focus-visible:bg-accent"
        >
          <PanelLeftIcon className="size-4" />
        </button>
      </div>

      {/* Action Row */}
      <div className="flex flex-col gap-px px-1.5 pt-1">
        {finding === null ? (
          <PanelRow onClick={() => setFinding("")}>
            <SearchIcon /> Search
          </PanelRow>
        ) : (
          <label className="flex h-7 items-center gap-2 rounded-sm bg-accent px-2 text-[12.5px] [&_svg]:size-3.5 [&_svg]:shrink-0 [&_svg]:text-muted-foreground">
            <SearchIcon />
            <input
              autoFocus
              value={finding}
              onChange={(event) => setFinding(event.target.value)}
              onKeyDown={(event) => event.key === "Escape" && setFinding(null)}
              placeholder="Search sessions"
              className="min-w-0 flex-1 bg-transparent outline-none placeholder:text-muted-foreground"
            />
            <button
              type="button"
              aria-label="Close search"
              onClick={() => setFinding(null)}
              className="rounded-sm outline-none hover:text-foreground"
            >
              <XIcon />
            </button>
          </label>
        )}
        <PanelRow
          disabled={isProcessing}
          title={isProcessing ? "Stop the active turn before starting a new chat" : "Start a new chat (Ctrl/Cmd+N)"}
          onClick={onCreateNewChat}
          className={cn(isProcessing && "opacity-50 cursor-not-allowed")}
        >
          <PlusIcon /> New chat
        </PanelRow>
      </div>

      {/* Sessions List */}
      <div className="min-h-0 flex-1 overflow-y-auto [scrollbar-width:thin]">
        {groups.map((group) => {
          const rows = sessions.filter(
            (each) =>
              (each.group || "Conversations") === group &&
              (!found || each.title.toLowerCase().includes(found))
          )
          return rows.length ? (
            <React.Fragment key={group}>
              <p className="px-3.5 pt-5 pb-1 text-xs text-muted-foreground">{group}</p>
              <div className="flex flex-col gap-px px-1.5">
                {rows.map((each) => {
                  const isRunningHere = isProcessing && each.id === activeSessionId
                  const isViewed = each.id === (viewingSessionId || activeSessionId)
                  const confirming = confirmDeleteId === each.id

                  return (
                    <div key={each.id} className="group/row relative flex items-center">
                      <PanelRow
                        chosen={isViewed}
                        onClick={() => {
                          setConfirmDeleteId(null)
                          onSelectSession(each.id)
                        }}
                        className={cn("pr-7", isRunningHere && "border-l-2 border-orange-400/80")}
                      >
                        {isRunningHere && (
                          <span
                            title="Currently running"
                            className="size-1.5 shrink-0 rounded-full bg-orange-400 animate-pulse"
                          />
                        )}
                        <span className="truncate">{each.title}</span>
                      </PanelRow>

                      {sessions.length > 0 && !isRunningHere && (
                        confirming ? (
                          <div
                            className="absolute right-1 flex items-center gap-0.5 rounded bg-[#141418] px-1 py-0.5 ring-1 ring-white/15"
                            onClick={(e) => e.stopPropagation()}
                          >
                            <button
                              type="button"
                              aria-label="Confirm delete session"
                              title="Confirm delete"
                              onClick={() => {
                                setConfirmDeleteId(null)
                                onDeleteSession(each.id)
                              }}
                              className="flex size-5 items-center justify-center rounded text-destructive hover:bg-destructive/15 cursor-pointer"
                            >
                              <CheckIcon className="size-3" />
                            </button>
                            <button
                              type="button"
                              aria-label="Cancel delete session"
                              title="Cancel"
                              onClick={() => setConfirmDeleteId(null)}
                              className="flex size-5 items-center justify-center rounded text-zinc-400 hover:bg-white/10 cursor-pointer"
                            >
                              <XIcon className="size-3" />
                            </button>
                          </div>
                        ) : (
                          <button
                            type="button"
                            aria-label="Delete session"
                            onClick={(e) => {
                              e.stopPropagation()
                              setConfirmDeleteId(each.id)
                            }}
                            className="absolute right-1 hidden size-5 items-center justify-center rounded text-muted-foreground/60 hover:text-destructive group-hover/row:flex cursor-pointer"
                          >
                            <Trash2 className="size-3" />
                          </button>
                        )
                      )}
                    </div>
                  )
                })}
              </div>
            </React.Fragment>
          ) : null
        })}
      </div>

      {/* Footer User Info & Settings */}
      <div className="flex items-center justify-between border-t border-border/40 p-2">
        <button
          type="button"
          onClick={onOpenSettings}
          className="group/settings flex flex-1 items-center gap-2 rounded-lg px-2 py-1.5 text-xs text-muted-foreground transition-all hover:bg-white/[0.05] hover:text-zinc-200 cursor-pointer"
          title="ND-AI Settings"
        >
          <div className="flex size-6 shrink-0 items-center justify-center rounded-md bg-orange-500/15 font-mono text-[10px] font-bold text-orange-400 uppercase ring-1 ring-orange-500/30">
            ND
          </div>
          <div className="flex min-w-0 flex-col text-left leading-tight">
            <span className="truncate text-xs font-medium text-zinc-200">ND-AI</span>
            <span className="truncate text-[10px] text-zinc-500">AI Settings</span>
          </div>
          <Settings2 className="ml-auto size-3.5 shrink-0 text-zinc-500 transition-colors group-hover/settings:text-zinc-200" />
        </button>
      </div>
    </aside>
  )
}
