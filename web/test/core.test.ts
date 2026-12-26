// @ts-expect-error Bun provides its test API at runtime. No ambient node types.
import { test, expect } from "bun:test"
import type { SessionEvent, WireInt64, Session } from "../src/gen/skid"
import { fold, layoutStrip, coalesceLedgerRows, durSec, hasLiveClock, beatReadout, tree, finishedLabel, accounts, projection } from "../src/fold"
import { accountKey, catalog, update, applyEvent, conversation, canSend, currentPrompt } from "../src/store"
import { claim, combined, reconcile, recoverClaim, restored, retry, probeable, type SessionDraft } from "../src/drafts"
import { parseInline, parseMarkdown } from "../src/markdown"
import { normalizeTitle, ConnectError, envelope, Frames, i64, isConnectRefusal, w64, bytesToBase64 } from "../src/wire"

function rejected(a: WireInt64, b: WireInt64) {
  // @ts-expect-error compare via i64
  a < b
  // @ts-expect-error compare via i64
  a > b
  // @ts-expect-error add via i64
  a + b
}

function event(n: number, payload: SessionEvent): SessionEvent {
  return { sessionId: "s", turnId: "same:id", seq: w64(BigInt(n)), ...payload }
}
const user: SessionEvent = { message: { role: "MESSAGE_ROLE_USER" } }
const answer: SessionEvent = { message: { role: "MESSAGE_ROLE_ASSISTANT", text: "late" } }
const end: SessionEvent = { turnLifecycle: {} }

test("turn ids can repeat and a closed turn can receive its first prompt late", () => {
  const events = [event(1, { turnLifecycle: { started: true } }), event(2, user), event(3, end),
    event(7, user), event(8, end), event(12, { ...answer, run: w64(11n) }),
    event(13, { ...end, run: w64(11n) }), event(14, { ...user, run: w64(11n) }),
    event(15, { turnLifecycle: { started: true }, run: w64(11n) })]
  const turns = fold(events, [], "same:id", 0n)
  expect(turns.map(t => t.rows.map(r => i64(r.event.seq)))).toEqual([[1n, 2n, 3n], [7n, 8n], [12n, 13n, 14n], [15n]])
  expect(turns.map(t => t.live)).toEqual([false, false, false, true])
})

test("a receipt cannot overtake intervening work", () => {
  const events = [event(1, answer), event(2, end), event(3, { ...answer, turnId: "other" }), event(4, user)]
  expect(fold(events, [], "", 0n).flatMap(t => t.rows.map(r => i64(r.event.seq)))).toEqual([1n,2n,3n,4n])
})

test("item correlation is scoped to run, unknown numeric enums remain readable", () => {
  const tool: SessionEvent = { itemId: "same", toolCall: { toolName: "read", intent: "look" } }
  const events = [event(1, tool), event(2, { itemId: "same", toolCall: { status: 1 } }),
    event(3, { ...tool, run: w64(1n) }), event(4, { message: { role: 4, text: "system" } }),
    event(5, { message: { role: 5, text: "child" } })]
  const rows = fold(events, [], "", 0n).flatMap(t => t.rows)
  expect(rows.map(r => r.event.message?.text || r.beat?.deeds[0].status)).toEqual(["1", "", "system", "child"])
  expect(rows[0].beat?.deeds[0]).toMatchObject({intent:"look",allSeqs:[1n,2n]})
})

test("only current pending opening is actionable", () => {
  const old = event(1, { interactionOpened: { providerRequestId: "old" } })
  const next = event(2, { interactionOpened: { providerRequestId: "new" } })
  expect(fold([old, next], [], "", 2n)[0].rows[0].beat?.deeds.map(d => d.status)).toEqual(["expired", "open"])
  const s: Session = { sessionId: "s", lifecycle: "LIFECYCLE_ACTIVE", firstPendingSeq: next.seq }
  expect(currentPrompt(s, next)).toBe(true)
  for (const patch of [{ run: w64(1n) }, { firstPendingSeq: old.seq }, { sessionId: "other" }])
    expect(currentPrompt({ ...s, ...patch }, next)).toBe(false)
  expect(currentPrompt({ ...s, lifecycle: "LIFECYCLE_ENDED" }, next)).toBe(false)
  expect(canSend(s)).toBe(false)
  expect(canSend({ ...s, nativeId: "bound" })).toBe(true)
  expect(canSend({ ...s, nativeId: "bound", unconfirmedSubmissionId: "id" })).toBe(false)
})

test("settled children fold, ancestors of waiting sessions stay pinned", () => {
  const list: Session[] = [{ sessionId: "a", lifecycle: "LIFECYCLE_ENDED" },
    { sessionId: "b", lifecycle: "LIFECYCLE_FAILED", parentId: "a" },
    { sessionId: "c", lifecycle: "LIFECYCLE_ENDED", parentId: "a" },
    { sessionId: "d", lifecycle: "LIFECYCLE_ACTIVE", waiting: true, parentId: "a" }]
  const { roots, needYouCount } = tree(new Map(list.map(s => [s.sessionId!, s])), new Set())
  expect(needYouCount).toBe(1)
  expect(roots[0].pinned).toBe(true)
  expect(finishedLabel(roots[0].children.slice(1))).toBe("2 finished · 1 failed")
})

test("catalog identity survives replica loss, absent readings clear all windows", () => {
  const state = catalog()
  const account = { provider: "PROVIDER_CLAUDE", profileKey: "p" } as const
  for (const hostId of ["z", "a"]) update(state, { hostUpdated: { hostId, profiles: [
    { key: "p", label: hostId, provider: account.provider },
  ] } })
  expect(accounts(state.hosts)[0][1].name).toBe("a")
  update(state, { usageUpdated: { ...account, reading: { week: {} } } })
  update(state, { hostUpdated: { hostId: "a" } })
  expect(state.usage.get(accountKey(account))?.reading).toEqual({ week: {} })
  update(state, { usageUpdated: account })
  expect(state.usage.get(accountKey(account))?.reading).toBeUndefined()
  update(state, { hostUpdated: { hostId: "z" } })
  expect(state.usage.size).toBe(0)
})

test("pace before paint floor, blocking deadlines, stale boundary and expiry", () => {
  const now = 1000000, reset = (h: number) => w64(BigInt(now + h * 3600000))
  const week = { usedMilliPercent: 50000, resetsAtUnixMs: reset(85.5) }
  const p = projection({ readAtUnixMs: w64(100001n), week, fable: { usedMilliPercent: 99999 } }, now)
  expect(p.week).toMatchObject({ width: 84, pace: -2, short: true })
  expect(p.fable).toMatchObject({ width: 2, short: true })
  expect(p.nextUsageTickMs).toBe(1)
  expect(projection({ readAtUnixMs: w64(100000n), week }, now).stale).toBe(true)
  expect(projection({ week: { resetsAtUnixMs: reset(0) } }, now).week).toBeUndefined()
  const spent = { usedMilliPercent: 100000 }
  expect(projection({ fiveHour: spent }, now).blocked).toBe("5h out")
  expect(projection({ week: spent, fiveHour: { ...spent, resetsAtUnixMs: reset(1) } }, now).blocked).toBe("out")
  expect(projection({ week: { ...spent, resetsAtUnixMs: reset(1) } }, now).blocked).toBe("week 60m")
})

test("ragged markdown is linear TSV, never padded to a rectangle", () => {
  const [large] = parseMarkdown("h|".repeat(16384) + "\n" + "---|".repeat(16384) + "\n1".repeat(16384))
  expect(large.kind).toBe("raw")
  expect(large.kind === "raw" && large.text).toBe("h\t".repeat(16383) + "h" + "\n1".repeat(16384))
  const wide = Array(16384).fill("v")
  const [block] = parseMarkdown("|a|b|\n|---|---|\n|" + wide.join("|") + "|\n|z|")
  expect(block).toEqual({ kind: "raw", text: "a\tb\n" + wide.join("\t") + "\nz" })
  expect(parseMarkdown("a|b\n---|---\n1|2")[0].kind).toBe("table")
  expect(parseMarkdown("a|b\n---|---\n" + "1|2\n".repeat(256))[0].kind).toBe("raw")
})

test("fences and table boundaries preserve literal text and ragged rows", () => {
  expect(parseMarkdown("~~~~js\n~~~\n\n[x](https://example.test)\n~~~~~")).toEqual([{ kind: "pre", language: "js", text: "~~~\n\n[x](https://example.test)" }])
  expect(parseMarkdown("  ~~~swift\n    a\n b\nc\n  ~~~")).toEqual([{ kind: "pre", language: "swift", text: "  a\nb\nc" }])
  const table = "a|b\n---|---\nc|d\n|\ne|f\n"
  expect(parseMarkdown(table + "#\nafter")).toEqual([
    { kind: "table", alignments: ["left","left"], rows: [["a","b"],["c","d"],[],["e","f"]] }, { kind: "h2", text: "" }, { kind: "p", text: "after" },
  ])
  expect(parseMarkdown(table + "  ~~~python\n  print(2**3 + 4**5)\n  ~~~~")[1]).toEqual({ kind: "pre", language: "python", text: "print(2**3 + 4**5)" })
  for (const bad of ["a|b\n---|---|---", "a \\| b\n------", "#!/bin/sh", "#include <stdio.h>", "#42", "####### text", "```foo``` is inline code\n\nnext"])
    expect(parseMarkdown(bad)).toEqual(bad.split(/\n\n+/).map(text => ({ kind: "p", text })))
  expect(parseMarkdown("a|b\n---|---\n```x```|y\nafter")).toEqual([{ kind: "table", alignments: ["left","left"], rows: [["a","b"],["```x```","y"],["after"]] }])
})

test("Connect framing survives byte boundaries and rejects trailing bytes and premature EOF", () => {
  const data = envelope({ snapshotReady: {} }), eof = envelope({})
  eof[0] = 2
  const frames = new Frames(), seen: unknown[] = []
  for (const byte of [...data, ...eof]) frames.feed(Uint8Array.of(byte), f => seen.push(f))
  frames.finish()
  expect(seen).toEqual([{ snapshotReady: {} }])
  expect(() => new Frames().feed(new Uint8Array([...eof, 0]), () => {})).toThrow("trailing")
  const bad = new Frames()
  bad.feed(data.slice(0, -1), () => {})
  expect(() => bad.finish()).toThrow("truncated")
  expect(atob(bytesToBase64(new Uint8Array(65538))).length).toBe(65538)
})

test("only debug detail or definitive Connect codes prove refusal", () => {
  const detail = { type: "skid.v1.RefusalDetail", debug: { message: "denied" } }
  expect(isConnectRefusal(new ConnectError({ details: [detail] }, 500))).toBe(true)
  expect(isConnectRefusal(new ConnectError({ details: [{ type: detail.type }] }, 500))).toBe(false)
  expect(isConnectRefusal(new ConnectError({ code: "unavailable" }, 503))).toBe(false)
  for (const code of ["invalid_argument", "resource_exhausted", "permission_denied", "unauthenticated",
    "failed_precondition", "not_found", "unimplemented"])
    expect(isConnectRefusal(new ConnectError({ code }, 400))).toBe(true)
})

test("UTF-8 partials reject a gap and queued duplicates still clear their role", () => {
  const c = conversation()
  const part = (offset: bigint, text: string): SessionEvent => ({
    message: { role: "MESSAGE_ROLE_ASSISTANT", text, partialOffset: w64(offset) },
  })
  applyEvent(c, event(10, answer))
  for (const e of [part(0n, "界"), part(1n, "wrong"), part(3n, "é")]) applyEvent(c, e)
  expect(c.partials.get("MESSAGE_ROLE_ASSISTANT")?.message?.text).toBe("界é")
  applyEvent(c, event(10, answer))
  expect(c.partials.size).toBe(0)
  expect(c.events).toHaveLength(1)
  applyEvent(c, part(0n, "tail"))
  applyEvent(c, event(11, end))
  expect(c.partials.size).toBe(0)
})

test("recover and retry use the stamped id, and only nonterminal sends reconcile", () => {
  const draft: SessionDraft = { text: "pending", model: "m", rev: "r" }
  const e = claim("__new__", draft, [], { new: { cwd: "/src", profileKey: "p" } }, "uuid")
  const pending = { entry: e, hadFiles: true }
  expect(recoverClaim(pending, {})?.status).toBe("refused")
  expect(recoverClaim(pending, { submissionState: "SUBMISSION_STATE_TAKEN" })).toBeNull()
  const interrupted = reconcile(e, { submissionState: "SUBMISSION_STATE_NOT_FOUND" }, true)!
  expect(interrupted.status).toBe("interrupted")
  expect(probeable(interrupted)).toBe(false)
  expect(retry(interrupted)).toEqual(e)
  expect(reconcile(e, { submissionState: "SUBMISSION_STATE_TAKEN" }, true)).toBeNull()
  const refused = reconcile(e, { submissionState: "SUBMISSION_STATE_REFUSED", answer: "denied" }, true)!
  expect(refused.reason).toBe("denied")
  expect(probeable(refused)).toBe(false)
  expect(retry(refused)).toBeUndefined()
  const late = reconcile(e, { submissionState: "SUBMISSION_STATE_UNCONFIRMED", turnOutcome: "TURN_OUTCOME_FAILED" })!
  expect(late.status).toBe("unconfirmed_exited")
  expect(probeable(late)).toBe(true)
  expect(restored({ text: "newer", rev: "b", model: "keep" }, refused, "c")).toEqual({
    rev: "c", text: "newer\n\npending", model: "keep", cwd: "/src", profileKey: "p", effort: undefined,
  })
  const file = { id: "f", filename: "f", mimeType: "", data: new Uint8Array(1) }
  expect(() => combined(Array(8).fill(file), [file])).toThrow()
  expect(() => combined([], [{ ...file, filename: "a\\b" }])).toThrow()
})

declare const Bun: { file(url: URL): { text(): Promise<string> } }
test("frozen light/dark tokens and Go title boundaries", async () => {
  const css = await Bun.file(new URL("../../internal/server/static/app.css", import.meta.url)).text()
  for (const [key, colors] of Object.entries({
    paper: "#ffffff, #000000", ink: "#141414, #e8e8e8", mid: "#515151, #acacac", "paper-mid": "#c2c2c2, #3c3c3c",
    "tint-solid": "#eaeaea, #171717", good: "#0f6b30, #3ddc6f", bad: "#b3261e, #ff5f56",
    faint: "rgb(20 20 20 / .22), rgb(232 232 232 / .30)", tint: "rgb(20 20 20 / .09), rgb(232 232 232 / .10)",
    tint2: "rgb(20 20 20 / .16), rgb(232 232 232 / .18)", "good-tint": "rgb(15 107 48 / .13), rgb(61 220 111 / .22)",
    "bad-tint": "rgb(179 38 30 / .13), rgb(255 95 86 / .22)",
  })) expect(css).toContain("--" + key + ": light-dark(" + colors + ")")
  expect(normalizeTitle("界".repeat(54))).toBe("界".repeat(53))
  expect(normalizeTitle("  a\ufeffb\u0085\t c\u0007\u202ed\u2066\u200d ")).toBe("a\ufeffb cd")
  expect(normalizeTitle("a".repeat(159) + " b")).toBe("a".repeat(159))
})

test("blockGrammar, tablesAndDelimiters, codeLanguageAndContents", () => {
  const li = (depth: number, marker: string, text: string) => ({ kind: "list", depth, marker, text })
  expect(parseMarkdown("# first\n## second ##\n### third\n###### sixth\n####### text\ncontinued\n\n- one\n  3) two\n      + three\n  * four\n5. five\n> quote\n> next")).toEqual([
    { kind: "h2", text: "first" }, { kind: "h2", text: "second" }, { kind: "h3", text: "third" },
    { kind: "h3", text: "sixth" }, { kind: "p", text: "####### text\ncontinued" },
    li(0,"–","one"), li(1,"3.","two"), li(2,"–","three"), li(1,"–","four"), li(0,"5.","five"),
    { kind: "blockquote", text: "quote\nnext" }])
  expect(parseMarkdown("- parent\n  continued\n  - child")).toEqual([li(0,"–","parent\ncontinued"), li(1,"–","child")])
  expect(parseMarkdown("  - nested\n    ```go\n    x()\n    ```")).toEqual([li(0,"–","nested"), { kind:"pre",language:"go",text:"x()" }])
  expect(parseMarkdown("-\tparent\n\t# head\n\t> quote\n\t~~~\n\tcode\n\t~~~")).toEqual([
    li(0,"–","parent"), {kind:"h2", text:"head"}, {kind:"blockquote", text:"quote"}, {kind:"pre", language:"", text:"code"}])
  const table = "name | count | note | delta\n:--- | ---: | :---: | ---\n| a\\|b | 2 | ok | −2.5% |\nc | 3 | ok | 1,200 | ignored\nd | 4\n# next"
  expect(parseMarkdown(table)).toEqual([{kind:"table", alignments:["left","right","center","right"],
    rows:[["name","count","note","delta"],["a|b","2","ok","−2.5%"],["c","3","ok","1,200"],["d","4"]]}, {kind:"h2",text:"next"}])
  for (const text of ["| a | b |\n| --- | x |", "pipe | prose\njust | words"])
    expect(parseMarkdown(text)).toEqual([{kind:"p",text}])
  const code = Array.from({length:17}, (_,i) => i+1).join("\n")
  for (const [input, language, text] of [["~~~~swift extra\n"+code+"\n~~~~~","swift",code],
    ["````\n```\n\n# code\n````","","```\n\n# code"], ["~~~go\nx\n","go","x"], ["~~~\n~~~","",""]])
    expect(parseMarkdown(input)).toEqual([{kind:"pre",language,text}])
})

test("recursive flanking, escapes, balanced links and exact backtick lengths", () => {
  expect(parseInline("**bold *both* `code` [link](https://test/(a))**")).toEqual([{tag:"strong",children:[
    "bold ",{tag:"em",children:["both"]}," ",{tag:"code",children:["code"]}," ",{tag:"a",href:"https://test/(a)",children:["link"]}]}])
  for (const text of ["2 * sqrt(s) + 3 * x", "foo_bar_baz", "foo__bar__baz", "[bad](javascript:alert(1))"])
    expect(parseInline(text).join("")).toBe(text)
  expect(parseInline("\\*~~strike~~``a`b``")).toEqual(["*",{tag:"del",children:["strike"]},{tag:"code",children:["a`b"]}])
  expect(parseInline("[__hi__](mailto:a@b)")).toEqual([{tag:"a",href:"mailto:a@b",children:[{tag:"strong",children:["hi"]}]}])
})

const timed = (n: number, e: SessionEvent) => event(n, { tsUnixMs:w64(BigInt(n*1000)), ...e })
const call = (n: number, name = "bash", summary = "cmd", done = false, itemId = "c") =>
  timed(n, { itemId, toolCall:{ toolName:name, summary, status:done ? "TOOL_CALL_STATUS_COMPLETED" : "TOOL_CALL_STATUS_IN_PROGRESS" } })
const ask = (n: number) => timed(n, { interactionOpened:{ providerRequestId:"q", permission:{toolCallId:"c", summary:"ok?"} } })
const resolve = (n: number, deny = false) => timed(n, { interactionResolved:{ providerRequestId:"q",
  disposition:deny ? "INTERACTION_DISPOSITION_DECLINED" : "INTERACTION_DISPOSITION_ACCEPTED" } })
const beats = (events: SessionEvent[], pending = 0n) => fold(events, [], "same:id", pending).flatMap(t => t.rows.flatMap(r => r.beat ?? []))
const active: Session = { lifecycle:"LIFECYCLE_ACTIVE", activeTurnId:"same:id" }

test("emphasis pairs around literal inner markers and nested runs", () => {
  for (const body of ["func(t *testing.T)", "glob *.ts and *.go", "check _test.go files"])
    expect(parseInline("**"+body+"**")).toEqual([{tag:"strong",children:[body]}])
  expect(parseInline("*italic **both***")).toEqual([{tag:"em",children:["italic ",{tag:"strong",children:["both"]}]}])
  expect(parseInline("***both* bold**")).toEqual([{tag:"strong",children:[{tag:"em",children:["both"]}," bold"]}])
  for (const [text, prefix, word] of [["**bold *italic***","bold ","italic"],["__bold _italic___","bold ","italic"],
    ["**Note: see *above***","Note: see ","above"]])
    expect(parseInline(text)).toEqual([{tag:"strong",children:[prefix,{tag:"em",children:[word]}]}])
})
test("unmatched closers skip previously rejected openers", () => {
  const text = "*a b_ ".repeat(32768), started = performance.now(), runs = parseInline(text)
  expect(performance.now()-started).toBeLessThan(150)
  expect(runs.join("")).toBe(text)
})
test("redundant delimiters collapse without deep nesting", () => {
  const stars = "*".repeat(16384), started = performance.now(), runs = parseInline(stars+"ok"+stars)
  expect(performance.now()-started).toBeLessThan(50)
  expect(typeof runs[0] !== "string" && runs[0].children[0]==="ok").toBe(true)
  expect(runs).toEqual([{tag:"strong",children:["ok"]}])
})
test("a completion older than the page preserves the running turn through backfill", () => {
  const page = [timed(3,{turnLifecycle:{started:true}}), ...Array.from({length:497},(_,i)=>timed(i+4,answer)),
    call(501), {...call(502,"agent","done",true,"a"),turnId:"A"}]
  expect(page.length).toBe(500)
  for (const batch of [page,[{...call(1,"agent","start",false,"a"),turnId:"A"},timed(2,{...end,turnId:"A"}),...page]]) {
    const turns = fold(batch, [], "same:id", 0n)
    expect(turns.map(t=>[t.id,t.live])).toEqual([["A",false],["same:id",true]])
    expect(turns[0].rows[0].beat?.deeds[0]).toMatchObject({state:"done",allSeqs:batch===page?[502n]:[1n,502n]})
    expect(turns[1].rows.at(-1)?.beat?.deeds[0]).toMatchObject({state:"running",seq:501n})
    expect(hasLiveClock(turns,active)).toBe(true)
  }
})
test("off-page completion preserves one beat through finish and backfill", () => {
  const older = [{...call(1,"agent","start",false,"a"),turnId:"A"},timed(2,{...end,turnId:"A"})]
  const page = [timed(3,{turnLifecycle:{started:true},tsUnixMs:w64(2000n)}),{...call(4),tsUnixMs:w64(2000n)},
    {...call(511,"agent","done",true,"a"),turnId:"A",tsUnixMs:w64(13000n)},
    {...call(512,"bash","done",true),tsUnixMs:w64(14000n)},{...call(513,"read","file",true,"r"),tsUnixMs:w64(15000n)}]
  for (const batch of [page,[...older,...page]]) for (const id of ["same:id",""]) {
    const turns = fold(id ? batch : [...batch,event(514,{...end,tsUnixMs:w64(16000n)})], [], id, 0n)
    expect(turns.map(t=>t.id)).toEqual(["A","same:id"])
    expect(turns[0].rows[0].beat?.closedMs).toBe(batch===page ? 13000 : 2000)
    expect(turns[1].live).toBe(!!id)
    expect(turns[1].rows.flatMap(r=>r.beat ? [layoutStrip(r.beat,16000).map(m=>m.width)] : [])).toEqual([[7,2]])
  }
})
test("a late background event stays on its closed tail", () => {
  const turns = fold([timed(1,end),call(2,"agent","done",true)], [], "", 0n)
  expect(turns.map(t=>t.rows.map(r=>i64(r.event.seq)))).toEqual([[1n,2n]])
})
test("turnless background permission does not interrupt the active turn", () => {
  const turns = fold([timed(1,{turnLifecycle:{started:true}}),call(2,"bash","busy",false,"b"),
    {...ask(3),turnId:""},{...resolve(4,true),turnId:""},timed(5,answer)], [], "same:id", 0n)
  expect(turns).toMatchObject([{live:true,rows:[{},{beat:{deeds:[{state:"running"},{status:"declined"}]}},{event:answer}]}])
  expect(hasLiveClock(turns,active)).toBe(true)
})

test("background requests, resolutions and unseen completions stay with their turn through backfill", () => {
  const first = call(1,"agent","sleep"), last = call(501,"agent","finished",true)
  const events = [timed(2,end),timed(3,{turnId:"next",turnLifecycle:{started:true}}),
    ...Array.from({length:497}, (_,i)=>timed(i+4,{...answer,turnId:"next"})), last]
  expect(events.length).toBe(500)
  for (const batch of [events, [first,...events], [first,...events.slice(0,-1),ask(501),resolve(502,true),call(503,"agent","finished",true)]]) {
    const turns = fold(batch, [], "next", 0n)
    expect(turns.map(t=>[t.id,t.live])).toEqual([["same:id",false],["next",true]])
    const work = turns[0].rows.flatMap(r=>r.beat?.deeds ?? [])
    expect(work[0]).toMatchObject({state:"done",object:"finished",allSeqs:batch===events?[501n]:[1n,i64(batch.at(-1)!.seq)]})
    if (batch.length > 501) expect(work[1]).toMatchObject({status:"declined", ownsSlot:false})
  }
  const late = fold([timed(1,end),timed(2,{turnId:"next",...answer}),ask(3),call(4),resolve(5),call(6,"bash","done",true)], [], "next", 0n)
  expect(late[1].live).toBe(true)
  expect(late[0].rows.at(-1)?.beat?.deeds).toMatchObject([{status:"accepted"},{state:"done", startMs:5000}])
})

test("only same-beat permissions hold tools, including either arrival order and late acceptance", () => {
  for (const pair of [[ask(2),call(3)],[call(2),ask(3)]]) {
    expect(beats(pair, i64(pair.find(e=>e.interactionOpened)!.seq))[0].deeds).toMatchObject([{ownsSlot:true,status:"open",held:{state:"running"}}])
    const allowed = beats([...pair,resolve(4),call(6,"bash","terminal",true)])[0]
    expect(allowed.deeds).toMatchObject([{status:"accepted"},{state:"done",startMs:4000,endMs:6000,gapMs:0,object:"terminal"}])
    expect(allowed.allSeqs).toEqual([2n,3n,4n,6n])
    expect(beats([...pair,resolve(4,true),call(6)])[0].deeds).toMatchObject([{status:"declined"}])
    const split = beats([...pair,timed(4,answer),resolve(5),call(6,"bash","done",true)])
    expect(split[1]).toMatchObject({closedMs:5000,deeds:[{runningAtBeatClose:true,state:"done",startMs:5000,endMs:6000}]})
    expect(split.flatMap(b=>b.allSeqs).sort()).toEqual([2n,3n,5n,6n])
  }
  expect(beats([ask(2),resolve(4),{...call(5),tsUnixMs:w64(3000n)}])[0].deeds[1]).toMatchObject({startMs:4000})
  const separate = beats([call(2),timed(3,answer),ask(4),resolve(5,true),call(6,"bash","done",true)])
  expect(separate[0].deeds[0]).toMatchObject({state:"done",allSeqs:[2n,6n]})
  expect(separate[1].deeds[0]).toMatchObject({status:"declined",ownsSlot:false})
})

test("frozen strips, true durations, exits, zero timestamps and inactive clocks", () => {
  const exit = timed(12,{sessionExited:{ok:true},turnId:""})
  const [beat] = beats([call(2),timed(3,answer),call(11,"bash","done",true)])
  expect(layoutStrip(beat,30000)[0]).toEqual({width:2,height:10,hollow:false,tone:"ink",gap:0})
  expect(coalesceLedgerRows(beat.deeds,1000,30000)[0]).toMatchObject({status:"9s",mark:{width:6},elapsedClock:"0:10"})
  for (const e of [exit,timed(12,end)]) {
    const stopped = beats([call(11),e])[0]
    expect(layoutStrip(stopped,50000)[0]).toMatchObject({width:4,hollow:true,tone:"mid"})
    expect(layoutStrip(beats([call(10),timed(11,user),e])[0],50000)[0].width).toBe(2)
  }
  for (const ms of [0,-1]) {
    expect(durSec(ms,5000,9000)).toBe(0)
    const turns = fold([{...call(1),tsUnixMs:w64(BigInt(ms))}], [], "same:id", 0n)
    expect(hasLiveClock(turns,active)).toBe(false)
    expect(beatReadout(turns[0].rows[0].beat!,10000)).toBe("")
  }
  const stale = beats([ask(1),timed(90,answer)])[0]
  expect(layoutStrip(stale,90000)[0]).toMatchObject({width:4,hollow:true})
  expect(coalesceLedgerRows(stale.deeds,0,90000)[0]).toMatchObject({status:"expired",elapsedClock:""})
  const turns = fold([call(1),timed(2,{turnId:"",titleUpdated:{}}),timed(3,{usageUpdated:{}})], [], "same:id", 0n)
  expect(turns[0].live).toBe(true)
  expect(hasLiveClock(turns,active)).toBe(true)
  expect(hasLiveClock(turns,{...active,lifecycle:"LIFECYCLE_ENDED"})).toBe(false)
  expect(beatReadout(turns[0].rows[0].beat!,4500)).toBe("cmd 4s")
  expect(beatReadout(beats([ask(2)],2n)[0],4000)).toBe("waiting ok?")
  const pending = { ...active, firstPendingSeq:w64(2n) }
  expect(hasLiveClock(fold([ask(2)], [], "", 2n),pending)).toBe(true)
  expect(hasLiveClock(fold([ask(2),exit], [], "", 2n),pending)).toBe(false)
  expect(hasLiveClock(fold([timed(1,answer)], [], "same:id", 0n),active)).toBe(false)
})

test("strip geometry, summary exceptions and same-directory read coalescing", () => {
  const [beat] = beats([call(1,"read","dir/a"),call(10,"read","dir/a",true),call(11,"read","dir/b",true,"b"),
    call(12,"read","dir/a",true,"again"),call(300,"edit","dir/c",true,"edit"),timed(301,end)])
  expect(layoutStrip(beat,0).map(m=>[m.width,m.height,m.gap])).toEqual([[6,4,0],[2,4,2],[2,4,2],[2,13,24]])
  expect(coalesceLedgerRows(beat.deeds,1000,0)).toMatchObject([
    {directory:"dir/",object:"a×2, b",mark:{width:6},endMs:12000,elapsedClock:"0:11"},{directory:"dir/",object:"c"}])
  expect(beatReadout(beat,0)).toEqual({count:"4",exceptions:["edit c","dir/a 9s"]})
})
