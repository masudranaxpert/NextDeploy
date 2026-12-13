import * as React from "react"
import { ArrowUpIcon, CornerUpLeftIcon, LockIcon, PencilIcon, XIcon } from "lucide-react"
import type { QueueState } from "./types"

interface QueueTrayProps {
  queue: QueueState
  onDeliverNow: () => void
  onPromote: (message: string) => void
  onRemove: (message: string, queueType: "steering" | "followUp") => void
}

export function QueueTray({
  queue,
  onDeliverNow,
  onPromote,
  onRemove,
}: QueueTrayProps) {
  const hasQueued = queue.steering.length > 0 || queue.followUp.length > 0
  if (!hasQueued) return null

  return (
    <div data-slot="queue-tray" className="mb-2 flex flex-col gap-1.5">
      <div className="glass-panel flex flex-col gap-1 rounded-xl p-1.5 text-xs">
        {queue.steering.map((msg, idx) => {
          const locked = idx < queue.liveSteered
          return (
            <div
              key={`steer-${idx}-${msg.slice(0, 24)}`}
              className="flex items-center justify-between gap-2 rounded-lg bg-foreground/[0.04] px-2.5 py-1.5"
            >
              <div className="min-w-0 flex-1">
                <div className="mb-0.5 flex items-center gap-1.5">
                  <span className="inline-flex items-center gap-1.5 text-[10.5px] font-medium text-amber-400">
                    <span className="size-1.5 rounded-full bg-amber-400 animate-pulse" />
                    {locked ? "Delivering steer" : "Steer queued"}
                  </span>
                  {locked && (
                    <span className="inline-flex items-center gap-0.5 text-[10px] text-muted-foreground">
                      <LockIcon className="size-2.5" /> Taken by model
                    </span>
                  )}
                </div>
                <p className="line-clamp-2 text-[12px] text-foreground/90 break-words">{msg}</p>
              </div>
              {!locked && (
                <div className="flex shrink-0 items-center gap-1">
                  <button
                    type="button"
                    title="Interrupt now & send immediately"
                    onClick={onDeliverNow}
                    className="inline-flex h-6 items-center gap-1 rounded-md bg-amber-500/20 px-2 text-[11px] font-medium text-amber-300 hover:bg-amber-500/30 transition-colors cursor-pointer"
                  >
                    <ArrowUpIcon className="size-3" /> Send now
                  </button>
                  <button
                    type="button"
                    title="Remove & edit in composer"
                    aria-label="Remove and edit queued steer"
                    onClick={() => onRemove(msg, "steering")}
                    className="inline-flex size-6 items-center justify-center rounded-md text-muted-foreground hover:bg-foreground/[0.08] hover:text-foreground transition-colors cursor-pointer"
                  >
                    <PencilIcon className="size-3" />
                  </button>
                </div>
              )}
            </div>
          )
        })}

        {queue.followUp.map((msg, idx) => (
          <div
            key={`follow-${idx}-${msg.slice(0, 24)}`}
            className="flex items-center justify-between gap-2 rounded-lg bg-foreground/[0.04] px-2.5 py-1.5"
          >
            <div className="min-w-0 flex-1">
              <div className="mb-0.5 flex items-center gap-1.5">
                <span className="inline-flex items-center gap-1.5 text-[10.5px] font-medium text-sky-400">
                  <span className="size-1.5 rounded-full bg-sky-400" />
                  Follow-up queued
                </span>
              </div>
              <p className="line-clamp-2 text-[12px] text-foreground/90 break-words">{msg}</p>
            </div>
            <div className="flex shrink-0 items-center gap-1">
              <button
                type="button"
                title="Promote to steer (interrupt next step)"
                onClick={() => onPromote(msg)}
                className="inline-flex h-6 items-center gap-1 rounded-md bg-foreground/[0.06] px-2 text-[11px] font-medium text-foreground/85 hover:bg-foreground/[0.12] transition-colors cursor-pointer"
              >
                <CornerUpLeftIcon className="size-3" /> Steer
              </button>
              <button
                type="button"
                title="Remove from queue"
                aria-label="Remove queued follow-up"
                onClick={() => onRemove(msg, "followUp")}
                className="inline-flex size-6 items-center justify-center rounded-md text-muted-foreground hover:bg-foreground/[0.08] hover:text-foreground transition-colors cursor-pointer"
              >
                <XIcon className="size-3" />
              </button>
            </div>
          </div>
        ))}
      </div>
    </div>
  )
}
