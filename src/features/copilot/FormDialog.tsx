import * as React from "react"
import { cn } from "@/lib/utils"
import type { FormPrompt } from "./types"

type FieldOption = {
  value: string
  label: string
  description?: string
  isOther?: boolean
}

type ParsedField =
  | {
      kind: "radio"
      name: string
      label: string
      description?: string
      required?: boolean
      defaultValue: string
      options: FieldOption[]
    }
  | {
      kind: "checkbox-group"
      name: string
      label: string
      description?: string
      defaultValues: string[]
      options: FieldOption[]
    }
  | {
      kind: "boolean"
      name: string
      label: string
      description?: string
      defaultValue?: boolean
      tristate?: boolean // booldeck card can be Yes / No / Skip
    }
  | {
      kind: "select"
      name: string
      label: string
      description?: string
      multiple?: boolean
      defaultValues: string[]
      options: FieldOption[]
    }
  | {
      kind: "textarea" | "input"
      inputType: string
      name: string
      label: string
      description?: string
      placeholder?: string
      required?: boolean
      defaultValue: string
    }

interface ParsedForm {
  title: string
  paragraphs: string[]
  submitLabel: string
  cancelLabel: string
  fields: ParsedField[]
}

function getLabelForElement(doc: Document, el: Element): string {
  const id = el.getAttribute("id")
  if (id) {
    const explicit = doc.querySelector(`label[for="${CSS?.escape ? CSS.escape(id) : id}"]`)
    if (explicit?.textContent?.trim()) return explicit.textContent.trim()
  }
  const wrappingLabel = el.closest("label")
  if (wrappingLabel) {
    const clone = wrappingLabel.cloneNode(true) as Element
    clone.querySelectorAll("input, select, textarea").forEach((n) => n.remove())
    const text = clone.textContent?.trim()
    if (text) return text
  }
  const fieldsetLegend = el.closest("fieldset")?.querySelector(":scope > legend")
  if (fieldsetLegend?.textContent?.trim()) return fieldsetLegend.textContent.trim()
  return (
    el.getAttribute("aria-label") ||
    el.getAttribute("data-label") ||
    el.getAttribute("name") ||
    ""
  ).trim()
}

export function parseOmpFormHtml(html: string): ParsedForm {
  const result: ParsedForm = {
    title: "",
    paragraphs: [],
    submitLabel: "Submit",
    cancelLabel: "Cancel",
    fields: [],
  }
  if (!html || typeof DOMParser === "undefined") return result

  const doc = new DOMParser().parseFromString(html, "text/html")
  const root = doc.querySelector("form") || doc.body

  const headingEl = root.querySelector("h1, h2, h3, legend, header")
  if (headingEl?.textContent?.trim()) {
    result.title = headingEl.textContent.trim()
  }

  root.querySelectorAll("p").forEach((p) => {
    const txt = p.textContent?.trim()
    if (txt && !p.closest("fieldset") && txt !== result.title) {
      result.paragraphs.push(txt)
    }
  })

  const submitBtn = root.querySelector('button[type="submit"], input[type="submit"]')
  if (submitBtn) {
    const label = (submitBtn.textContent || submitBtn.getAttribute("value") || "").trim()
    if (label) result.submitLabel = label
  }
  const cancelBtn = root.querySelector('button[data-cancel], button[value="cancel"]')
  if (cancelBtn?.textContent?.trim()) {
    result.cancelLabel = cancelBtn.textContent.trim()
  }

  const seenRadioNames = new Set<string>()
  const seenCheckNames = new Set<string>()
  const seenFields = new Set<Element>()

  // First process <booldeck> cards (omp form extension for yes/no/skip cards)
  root.querySelectorAll("booldeck, [data-booldeck]").forEach((deck) => {
    const cards = deck.querySelectorAll("[name], card, fieldset, input[type='checkbox']")
    cards.forEach((card) => {
      if (seenFields.has(card)) return
      const name = card.getAttribute("name") || card.getAttribute("data-name")
      if (!name) return
      seenFields.add(card)
      seenCheckNames.add(name)
      const cardLabel =
        card.getAttribute("label") ||
        card.getAttribute("data-label") ||
        card.querySelector("legend, h4, h5, strong, span")?.textContent?.trim() ||
        name
      const desc = card.querySelector("p, small, [data-description]")?.textContent?.trim()
      const def =
        card.hasAttribute("checked") || card.getAttribute("value") === "true"
          ? true
          : card.getAttribute("value") === "false"
            ? false
            : undefined
      result.fields.push({
        kind: "boolean",
        name,
        label: cardLabel,
        description: desc && desc !== cardLabel ? desc : undefined,
        defaultValue: def,
        tristate: true,
      })
    })
  })

  // Process remaining standard controls in document order
  const controls = root.querySelectorAll("input, select, textarea")
  controls.forEach((el) => {
    if (seenFields.has(el)) return
    const tag = el.tagName.toLowerCase()
    const name = el.getAttribute("name") || ""
    if (!name) return

    const type = (el.getAttribute("type") || "text").toLowerCase()
    if (type === "submit" || type === "button" || type === "reset" || type === "hidden") return

    if (tag === "input" && type === "radio") {
      if (seenRadioNames.has(name)) return
      seenRadioNames.add(name)
      const radios = Array.from(root.querySelectorAll(`input[type="radio"][name="${name}"]`))
      radios.forEach((r) => seenFields.add(r))
      const fs = el.closest("fieldset")
      const groupLabel =
        fs?.querySelector(":scope > legend")?.textContent?.trim() ||
        fs?.getAttribute("aria-label") ||
        name
      const desc = fs?.querySelector(":scope > p")?.textContent?.trim()
      let defaultVal = ""
      const options: FieldOption[] = radios.map((r) => {
        const val = r.getAttribute("value") || getLabelForElement(doc, r)
        const optLabel = getLabelForElement(doc, r) || val
        const optDesc = r.getAttribute("data-description") || undefined
        const isOther = r.hasAttribute("data-other") || /^other$/i.test(val)
        if (r.hasAttribute("checked")) defaultVal = val
        return { value: val, label: optLabel, description: optDesc, isOther }
      })
      result.fields.push({
        kind: "radio",
        name,
        label: groupLabel,
        description: desc,
        required: el.hasAttribute("required"),
        defaultValue: defaultVal || options[0]?.value || "",
        options,
      })
      return
    }

    if (tag === "input" && type === "checkbox") {
      if (seenCheckNames.has(name)) return
      seenCheckNames.add(name)
      const boxes = Array.from(root.querySelectorAll(`input[type="checkbox"][name="${name}"]`))
      boxes.forEach((b) => seenFields.add(b))
      if (boxes.length === 1 && !boxes[0].hasAttribute("value")) {
        result.fields.push({
          kind: "boolean",
          name,
          label: getLabelForElement(doc, boxes[0]) || name,
          defaultValue: boxes[0].hasAttribute("checked"),
          tristate: false,
        })
      } else {
        const fs = el.closest("fieldset")
        const groupLabel =
          fs?.querySelector(":scope > legend")?.textContent?.trim() ||
          getLabelForElement(doc, el) ||
          name
        const defaults: string[] = []
        const options: FieldOption[] = boxes.map((b) => {
          const val = b.getAttribute("value") || getLabelForElement(doc, b)
          const optLabel = getLabelForElement(doc, b) || val
          if (b.hasAttribute("checked")) defaults.push(val)
          return {
            value: val,
            label: optLabel,
            description: b.getAttribute("data-description") || undefined,
            isOther: b.hasAttribute("data-other") || /^other$/i.test(val),
          }
        })
        result.fields.push({
          kind: "checkbox-group",
          name,
          label: groupLabel,
          defaultValues: defaults,
          options,
        })
      }
      return
    }

    if (tag === "select") {
      seenFields.add(el)
      const multiple = el.hasAttribute("multiple")
      const options: FieldOption[] = []
      const defaultValues: string[] = []
      el.querySelectorAll("option").forEach((opt) => {
        const val = opt.getAttribute("value") ?? opt.textContent?.trim() ?? ""
        const lbl = opt.textContent?.trim() || val
        options.push({ value: val, label: lbl })
        if (opt.hasAttribute("selected")) defaultValues.push(val)
      })
      if (!multiple && defaultValues.length === 0 && options[0]) {
        defaultValues.push(options[0].value)
      }
      result.fields.push({
        kind: "select",
        name,
        label: getLabelForElement(doc, el) || name,
        multiple,
        defaultValues,
        options,
      })
      return
    }

    if (tag === "textarea") {
      seenFields.add(el)
      result.fields.push({
        kind: "textarea",
        inputType: "textarea",
        name,
        label: getLabelForElement(doc, el) || name,
        placeholder: el.getAttribute("placeholder") || undefined,
        required: el.hasAttribute("required"),
        defaultValue: el.textContent || el.getAttribute("value") || "",
      })
      return
    }

    seenFields.add(el)
    result.fields.push({
      kind: "input",
      inputType: type,
      name,
      label: getLabelForElement(doc, el) || name,
      placeholder: el.getAttribute("placeholder") || undefined,
      required: el.hasAttribute("required"),
      defaultValue: el.getAttribute("value") || "",
    })
  })

  return result
}

export function FormDialog({
  prompt,
  onSubmit,
  onCancel,
}: {
  prompt: FormPrompt
  onSubmit: (data: Record<string, unknown>) => void
  onCancel: () => void
}) {
  const parsed = React.useMemo(() => parseOmpFormHtml(prompt.html), [prompt.html])

  const [values, setValues] = React.useState<Record<string, unknown>>(() => {
    const init: Record<string, unknown> = {}
    for (const f of parsed.fields) {
      if (f.kind === "radio" || f.kind === "input" || f.kind === "textarea") {
        init[f.name] = f.defaultValue
      } else if (f.kind === "checkbox-group") {
        init[f.name] = f.defaultValues
      } else if (f.kind === "select") {
        init[f.name] = f.multiple ? f.defaultValues : f.defaultValues[0] ?? ""
      } else if (f.kind === "boolean") {
        if (f.defaultValue !== undefined) init[f.name] = f.defaultValue
      }
    }
    return init
  })
  const [otherText, setOtherText] = React.useState<Record<string, string>>({})
  const [fallbackResponse, setFallbackResponse] = React.useState("")

  React.useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") onCancel()
    }
    window.addEventListener("keydown", onKey)
    return () => window.removeEventListener("keydown", onKey)
  }, [onCancel])

  const handleSubmit = (e: React.FormEvent) => {
    e.preventDefault()
    if (parsed.fields.length === 0) {
      onSubmit({ response: fallbackResponse.trim() })
      return
    }
    const payload: Record<string, unknown> = {}
    for (const f of parsed.fields) {
      const val = values[f.name]
      if (f.kind === "boolean") {
        if (typeof val === "boolean") payload[f.name] = val
      } else if (f.kind === "checkbox-group") {
        const arr = Array.isArray(val) ? [...val] : []
        const custom = (otherText[f.name] || "").trim()
        if (custom) {
          const idx = arr.findIndex((x) => /^other$/i.test(String(x)))
          if (idx >= 0) arr[idx] = custom
          else arr.push(custom)
        }
        payload[f.name] = arr
      } else if (f.kind === "radio") {
        const custom = (otherText[f.name] || "").trim()
        if (/^other$/i.test(String(val)) && custom) {
          payload[f.name] = custom
        } else {
          payload[f.name] = val ?? ""
        }
      } else if (f.kind === "input" && f.inputType === "number") {
        const num = Number(val)
        payload[f.name] = Number.isFinite(num) && String(val).trim() !== "" ? num : String(val ?? "")
      } else {
        payload[f.name] = val ?? ""
      }
    }
    onSubmit(payload)
  }

  return (
    <form
      data-slot="form-dialog"
      onSubmit={handleSubmit}
      className="glass-panel flex flex-col gap-3.5 rounded-md border border-orange-500/25 px-4 py-3.5 shadow-lg"
    >
      <div className="flex items-center justify-between gap-2">
        <p className="text-[11.5px] font-medium text-status-interrupted">
          {parsed.title || "Input needed"}
        </p>
      </div>

      {parsed.paragraphs.map((p, idx) => (
        <p key={idx} className="text-[13px] leading-relaxed text-zinc-200 whitespace-pre-wrap">
          {p}
        </p>
      ))}

      {parsed.fields.map((f) => {
        if (f.kind === "radio") {
          const current = String(values[f.name] ?? "")
          const selectedOpt = f.options.find((o) => o.value === current)
          return (
            <fieldset key={f.name} className="flex flex-col gap-2">
              <legend className="text-[13px] font-medium text-zinc-100">{f.label}</legend>
              {f.description && <p className="text-[12px] text-muted-foreground">{f.description}</p>}
              <div className="flex flex-col gap-1.5">
                {f.options.map((o) => {
                  const active = current === o.value
                  return (
                    <button
                      key={o.value}
                      type="button"
                      aria-pressed={active}
                      onClick={() => setValues((all) => ({ ...all, [f.name]: o.value }))}
                      className={cn(
                        "flex flex-col items-start rounded-sm border px-3 py-1.5 text-left text-[13px] transition-colors outline-none focus-visible:ring-2 focus-visible:ring-ring/60 cursor-pointer",
                        active ? "glass-chosen border-transparent" : "border-border/60 hover:bg-accent"
                      )}
                    >
                      <span>{o.label}</span>
                      {o.description && <span className="text-[11.5px] text-muted-foreground">{o.description}</span>}
                    </button>
                  )
                })}
                {(selectedOpt?.isOther || f.options.some((o) => o.isOther)) && (
                  <input
                    value={otherText[f.name] || ""}
                    onChange={(e) => {
                      const next = e.target.value
                      setOtherText((all) => ({ ...all, [f.name]: next }))
                      const otherOpt = f.options.find((o) => o.isOther)
                      if (otherOpt && next) setValues((all) => ({ ...all, [f.name]: otherOpt.value }))
                    }}
                    placeholder="Or specify custom answer…"
                    className="h-8 rounded-sm bg-background/60 px-2.5 text-[13px] outline-none placeholder:text-muted-foreground"
                  />
                )}
              </div>
            </fieldset>
          )
        }

        if (f.kind === "checkbox-group") {
          const picked = Array.isArray(values[f.name]) ? (values[f.name] as string[]) : []
          const toggle = (val: string) =>
            setValues((all) => {
              const cur = Array.isArray(all[f.name]) ? (all[f.name] as string[]) : []
              return {
                ...all,
                [f.name]: cur.includes(val) ? cur.filter((x) => x !== val) : [...cur, val],
              }
            })
          return (
            <fieldset key={f.name} className="flex flex-col gap-2">
              <legend className="text-[13px] font-medium text-zinc-100">{f.label}</legend>
              <div className="flex flex-col gap-1.5">
                {f.options.map((o) => {
                  const active = picked.includes(o.value)
                  return (
                    <button
                      key={o.value}
                      type="button"
                      aria-pressed={active}
                      onClick={() => toggle(o.value)}
                      className={cn(
                        "flex flex-col items-start rounded-sm border px-3 py-1.5 text-left text-[13px] transition-colors outline-none cursor-pointer",
                        active ? "glass-chosen border-transparent" : "border-border/60 hover:bg-accent"
                      )}
                    >
                      <span>{o.label}</span>
                      {o.description && <span className="text-[11.5px] text-muted-foreground">{o.description}</span>}
                    </button>
                  )
                })}
                {f.options.some((o) => o.isOther) && (
                  <input
                    value={otherText[f.name] || ""}
                    onChange={(e) => setOtherText((all) => ({ ...all, [f.name]: e.target.value }))}
                    placeholder="Or type custom option…"
                    className="h-8 rounded-sm bg-background/60 px-2.5 text-[13px] outline-none placeholder:text-muted-foreground"
                  />
                )}
              </div>
            </fieldset>
          )
        }

        if (f.kind === "boolean") {
          const val = values[f.name] as boolean | undefined
          return (
            <div key={f.name} className="flex items-center justify-between gap-3 rounded-sm border border-border/50 px-3 py-2">
              <div className="min-w-0 flex-1">
                <p className="text-[13px] font-medium text-zinc-100">{f.label}</p>
                {f.description && <p className="text-[11.5px] text-muted-foreground">{f.description}</p>}
              </div>
              <div className="flex shrink-0 items-center gap-1">
                <button
                  type="button"
                  onClick={() => setValues((all) => ({ ...all, [f.name]: true }))}
                  className={cn(
                    "h-7 rounded px-2.5 text-[12px] transition-colors cursor-pointer",
                    val === true ? "glass-chosen text-foreground" : "bg-white/[0.04] text-muted-foreground hover:bg-accent"
                  )}
                >
                  Yes
                </button>
                <button
                  type="button"
                  onClick={() => setValues((all) => ({ ...all, [f.name]: false }))}
                  className={cn(
                    "h-7 rounded px-2.5 text-[12px] transition-colors cursor-pointer",
                    val === false ? "bg-destructive/20 text-destructive" : "bg-white/[0.04] text-muted-foreground hover:bg-accent"
                  )}
                >
                  No
                </button>
                {f.tristate && (
                  <button
                    type="button"
                    onClick={() => setValues((all) => ({ ...all, [f.name]: undefined }))}
                    className={cn(
                      "h-7 rounded px-2 text-[11px] transition-colors cursor-pointer",
                      val === undefined ? "bg-white/10 text-zinc-200" : "text-muted-foreground hover:bg-accent"
                    )}
                  >
                    Skip
                  </button>
                )}
              </div>
            </div>
          )
        }

        if (f.kind === "select") {
          const current = values[f.name]
          return (
            <label key={f.name} className="flex flex-col gap-1.5">
              <span className="text-[12.5px] font-medium text-zinc-200">{f.label}</span>
              <select
                multiple={f.multiple}
                value={current as any}
                onChange={(e) => {
                  if (f.multiple) {
                    const selected = Array.from(e.currentTarget.selectedOptions).map((o) => o.value)
                    setValues((all) => ({ ...all, [f.name]: selected }))
                  } else {
                    setValues((all) => ({ ...all, [f.name]: e.currentTarget.value }))
                  }
                }}
                className="min-h-8 rounded-sm border border-border/60 bg-background/70 px-2.5 py-1.5 text-[13px] outline-none"
              >
                {f.options.map((o) => (
                  <option key={o.value} value={o.value}>
                    {o.label}
                  </option>
                ))}
              </select>
            </label>
          )
        }

        if (f.kind === "textarea") {
          return (
            <label key={f.name} className="flex flex-col gap-1.5">
              <span className="text-[12.5px] font-medium text-zinc-200">{f.label}</span>
              <textarea
                rows={3}
                required={f.required}
                placeholder={f.placeholder}
                value={String(values[f.name] ?? "")}
                onChange={(e) => setValues((all) => ({ ...all, [f.name]: e.target.value }))}
                className="rounded-sm bg-background/60 p-2 text-[13px] outline-none placeholder:text-muted-foreground"
              />
            </label>
          )
        }

        return (
          <label key={f.name} className="flex flex-col gap-1.5">
            <span className="text-[12.5px] font-medium text-zinc-200">{f.label}</span>
            <input
              type={f.inputType}
              required={f.required}
              placeholder={f.placeholder}
              value={String(values[f.name] ?? "")}
              onChange={(e) => setValues((all) => ({ ...all, [f.name]: e.target.value }))}
              className="h-8 rounded-sm bg-background/60 px-2.5 text-[13px] outline-none placeholder:text-muted-foreground"
            />
          </label>
        )
      })}

      {parsed.fields.length === 0 && (
        <textarea
          rows={2}
          value={fallbackResponse}
          onChange={(e) => setFallbackResponse(e.target.value)}
          placeholder="Type your response…"
          className="rounded-sm bg-background/60 p-2 text-[13px] outline-none placeholder:text-muted-foreground"
        />
      )}

      <div className="flex justify-end gap-2 pt-1">
        <button
          type="button"
          onClick={onCancel}
          className="h-7 rounded-sm px-3 text-[12.5px] text-muted-foreground hover:bg-accent cursor-pointer"
        >
          {parsed.cancelLabel}
        </button>
        <button
          type="submit"
          className="glass-chosen h-7 rounded-sm px-3 text-[12.5px] cursor-pointer"
        >
          {parsed.submitLabel}
        </button>
      </div>
    </form>
  )
}
