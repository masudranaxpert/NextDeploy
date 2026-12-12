import * as React from "react"
import { ArrowUpIcon, CornerUpLeftIcon, LockIcon, PencilIcon, XIcon } from "lucide-react"
import { cn } from "@/lib/utils"
import type { QueueState } from "./types"

interface QueueTrayProps {
  queue: QueueState
  isProcessing: boolean
  busyMode: "steer" | "followUp"
  onBusyModeChange: (mode: "steer" | "followUp") => void
  onDeliverNow: () => void
  onPromote: (message: string) => void
  onRemove: (message: string, queueType: "steering" | "followUp") => void
}

export function QueueTray({
  queue,
  isProcessing,
  busyMode,
  onBusyModeChange,
  onDeliverNow,
  onPromote,
  onRemove,
}: QueueTrayProps) {
  const hasQueued = queue.steering.length > 0 || queue.followUp.length > 0
  if (!isProcessing && !hasQueued) return null

  return (
    <div data-slot="queue-tray" className="mb-2 flex flex-col gap-1.5">
      {hasQueued && (
        <div className="flex flex-col gap-1 rounded-xl border border-orange-500/25 bg-orange-500/[0.06] p-2 text-xs backdrop-blur-md">
          {queue.steering.map((msg, idx) => {
            const locked = idx < queue.liveSteered
            return (
              <div
                key={`steer-${idx}-${msg.slice(0, 24)}`}
                className="flex items-start justify-between gap-2 rounded-lg bg-black/25 px-2.5 py-1.5"
              >
                <div className="min-w-0 flex-1">
                  <div className="mb-0.5 flex items-center gap-1.5">
                    <span className="inline-flex items-center gap-1 rounded-full border border-orange-500/30 bg-orange-500/15 px-1.5 py-px font-mono text-[10px] font-semibold uppercase tracking-wide text-orange-300">
                      <span className="size-1.5 rounded-full bg-orange-400 animate-pulse" />
                      {locked ? "Delivering steer" : "Steer queued"}
                    </span>
                    {locked && (
                      <span className="inline-flex items-center gap-0.5 text-[10px] text-zinc-400">
                        <LockIcon className="size-2.5" /> Taken by model
                      </span>
                    )}
                  </div>
                  <p className="line-clamp-2 text-[12px] text-zinc-200 break-words">{msg}</p>
                </div>
                <div className="flex shrink-0 items-center gap-1 pt-0.5">
                  {!locked && (
                    <>
                      <button
                        type="button"
                        title="Interrupt now & send immediately"
                        onClick={onDeliverNow}
                        className="inline-flex h-6 items-center gap-1 rounded-md bg-orange-500/90 px-2 text-[11px] font-medium text-white hover:bg-orange-500 transition-colors cursor-pointer"
                      >
                        <ArrowUpIcon className="size-3" /> Send now
                      </button>
                      <button
                        type="button"
                        title="Remove & edit in composer"
                        aria-label="Remove and edit queued steer"
                        onClick={() => onRemove(msg, "steering")}
                        className="inline-flex size-6 items-center justify-center rounded-md bg-white/[0.07] text-zinc-300 hover:bg-white/[0.15] hover:text-white transition-colors cursor-pointer"
                      >
                        <PencilIcon className="size-3" />
                      </button>
                    </>
                  )}
                </div>
              </div>
            )
          })}

          {queue.followUp.map((msg, idx) => (
            <div
              key={`follow-${idx}-${msg.slice(0, 24)}`}
              className="flex items-start justify-between gap-2 rounded-lg bg-black/25 px-2.5 py-1.5"
            >
              <div className="min-w-0 flex-1">
                <div className="mb-0.5 flex items-center gap-1.5">
                  <span className="inline-flex items-center gap-1 rounded-full border border-sky-500/30 bg-sky-500/15 px-1.5 py-px font-mono text-[10px] font-semibold uppercase tracking-wide text-sky-300">
                    Follow-up queued
                  </span>
                </div>
                <p className="line-clamp-2 text-[12px] text-zinc-200 break-words">{msg}</p>
              </div>
              <div className="flex shrink-0 items-center gap-1 pt-0.5">
                <button
                  type="button"
                  title="Promote to steer (interrupt next step)"
                  onClick={() => onPromote(msg)}
                  className="inline-flex h-6 items-center gap-1 rounded-md border border-orange-500/30 bg-orange-500/15 px-2 text-[11px] font-medium text-orange-300 hover:bg-orange-500/25 transition-colors cursor-pointer"
                >
                  <CornerUpLeftIcon className="size-3" /> Steer
                </button>
                <button
                  type="button"
                  title="Remove from queue"
                  aria-label="Remove queued follow-up"
                  onClick={() => onRemove(msg, "followUp")}
                  className="inline-flex size-6 items-center justify-center rounded-md bg-white/[0.07] text-zinc-300 hover:bg-white/[0.15] hover:text-white transition-colors cursor-pointer"
                >
                  <XIcon className="size-3" />
                </button>
              </div>
            </div>
          ))}
        </div>
      )}

      {isProcessing && (
        <div className="flex items-center justify-between px-1 text-[11px] text-zinc-400">
          <span>Sending while busy will queue as:</span>
          <div className="inline-flex rounded-md border border-white/[0.08] bg-white/[0.03] p-0.5">
            <button
              type="button"
              onClick={() => onBusyModeChange("steer")}
              className={cn(
                "rounded px-2 py-0.5 text-[11px] transition-colors cursor-pointer",
                busyMode === "steer" ? "bg-orange-500/20 text-orange-300 font-medium" : "text-zinc-400 hover:text-zinc-200"
              )}
              title="Interrupt after current tool step"
            >
              Steer
            </button>
            <button
              type="button"
              onClick={() => onBusyModeChange("followUp")}
              className={cn(
                "rounded px-2 py-0.5 text-[11px] transition-colors cursor-pointer",
                busyMode === "followUp" ? "bg-sky-500/20 text-sky-300 font-medium" : "text-zinc-400 hover:text-zinc-200"
              )}
              title="Wait until full turn finishes"
            >
              Follow-up
            </button>
          </div>
        </div>
      )}
    </div>
  )
}
