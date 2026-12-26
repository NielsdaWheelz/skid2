// Bun drives the browser over BiDi. No browser libraries or instrumented client build.
declare const Bun: {
  argv: string[]
  sleep(ms: number): Promise<void>
  file(path: string): { text(): Promise<string>, json(): Promise<any> }
  write(path: string, data: string): Promise<number>
  build(options: object): Promise<{ outputs: Blob[] }>
}
const cfg = JSON.parse(Bun.argv[2])
const socket = new WebSocket(Bun.argv[3])
const requests = new Map<number, { resolve(x: any): void, reject(e: unknown): void }>()
const errors: string[] = []
let number = 0, tab = "", seed = "", workerSeq = 10000
const sleep = Bun.sleep
const q = JSON.stringify
function check(ok: unknown, reason: string) {
  if (!ok) throw Error(reason)
}
socket.onmessage = ({ data }) => {
  const m = JSON.parse(data)
  if (m.method === "log.entryAdded") {
    const p = m.params
    if (p.type === "javascript" || p.level === "error") errors.push((p.type === "javascript" ? "pageerror " : "console.error ") + p.text + q(p.stackTrace))
  }
  const request = requests.get(m.id)
  if (!request) return
  requests.delete(m.id)
  if (m.error) request.reject(Error(m.message))
  else request.resolve(m.result)
}
function bidi(method: string, params: object = {}): Promise<any> {
  return new Promise((resolve, reject) => {
    requests.set(++number, { resolve, reject })
    socket.send(q({ id: number, method, params }))
  })
}
async function control(name: string, body?: any) {
  const res = await fetch(cfg.control + "/" + name, { method: "POST", body: q(body) })
  return res.json() as Promise<any>
}
async function js(expression: string, context = tab) {
  const r = await bidi("script.evaluate", {
    expression: `(async()=>{return JSON.stringify(await (${expression}))})()`, target: { context }, awaitPromise: true,
  })
  if (r.type === "exception") throw Error(r.exceptionDetails.text + " in " + expression.slice(0, 180))
  return r.result.value === undefined ? undefined : JSON.parse(r.result.value)
}
const run = (body: string, context = tab) => js(`(async()=>{${body}})()`, context)
async function until(test: string, context = tab) {
  const start = Date.now()
  while (Date.now() - start < 10000) {
    if (await js(test, context)) return
    await sleep(12)
  }
  throw Error("timeout " + test + " " + await js("location.href+' '+document.body.innerText.slice(-600)", context))
}
const click = (selector: string) => js(`$(${q(selector)}).click()`)
const fill = (field: string, value: string, context = tab) => js(`edit(${q(field)},${q(value)})`, context)
const connected = `document.body?.dataset.connected==='true'`
async function load(hash = "new", context = tab) {
  await bidi("browsingContext.navigate", { context, url: cfg.hub + "/#" + hash, wait: "complete" })
  await until(connected, context)
}
async function reload() {
  await bidi("browsingContext.reload", { context: tab, wait: "complete" })
  await until(connected)
}
const createTab = async () => (await bidi("browsingContext.create", { type: "tab" })).context
const select = (id: string) => click(`nav [data-id="${id}"]`)
const waitFor = async (s: string) => until(`$(${q(s)})`)
const emit = (...events: object[]) => control("emit", {
  events: events.map(e => ({ sessionId: seed, workerSeq: String(++workerSeq), turnId: String(workerSeq), ...e })),
})
const message = (text: string, partialOffset?: string) => ({ message: { role: "MESSAGE_ROLE_ASSISTANT", text, partialOffset } })

// Delay real HTTP calls at their boundary and inspect the serialized body.
// Never synthesize a response, a receipt, an IDB transaction or a lock.
const preload = `() => {
  const $ = window.$ = selector => document.querySelector(selector)
  window.edit = (s,v) => { $(s).value=v; $(s).dispatchEvent(new Event("input")) }
  window.mod = selector => $(selector).dispatchEvent(new KeyboardEvent("keydown",{key:"Enter",ctrlKey:true,bubbles:true}))
  window.attach = (name,size=5) => {
    const dt=new DataTransfer()
    dt.items.add(new File([new Uint8Array(size)],name))
    $("#picker").files=dt.files
    $("#picker").dispatchEvent(new Event("change"))
  }
  const request = r => new Promise((resolve,reject)=>{
    r.onsuccess=()=>resolve(r.result)
    r.onerror=()=>reject(r.error)
  })
  const inFlight = async mode => {
    const db=await request(indexedDB.open("skid-v8"))
    const store=db.transaction("inFlight",mode).objectStore("inFlight")
    db.close()
    return store
  }
  window.out = async () => request((await inFlight("readonly")).getAll())
  window.holdSend = async () => {
    const store=await inFlight("readwrite")
    window.busy=true
    function hold(){store.count().onsuccess=()=>{if(busy)hold()}}
    hold()
    $('#send').click()
    if(!$('#send').disabled)throw Error('late claim guard')
  }
  window.calls=[]
  window.count = name => calls.filter(c=>c.name===name).length
  const send=fetch
  window.fetch=async (path,init)=>{
    const name=path.split("/").pop()
    const body=typeof init?.body==="string"? JSON.parse(init.body):{}
    const call={name,body}
    calls.push(call)
    if(name==="History" && body.limit===1 && sessionStorage.abortPrompt && count("Watch")===1)
      return send(path,{...init,signal:AbortSignal.abort()})
    if((window.hold===name && body.limit!==1) || name==="Watch" && sessionStorage.offline) await new Promise(resolve=>window.release=()=>{window.hold="";resolve()})
    const response=await send(path,init)
    call.status=response.status
    if(name==="History" && body.limit===500) window.pageAt=performance.now()
    return response
  }
  window.seqs=()=>Array.from(document.querySelectorAll("#turns article > [data-seq]"),el=>Number(el.dataset.seq))
  window.range=(lo,hi)=>{
    const events=seqs().flatMap(n=>{
      if(n<=14 || n>550 || n%10!==6)return [n]
      const row=$('#turns details[data-seq="'+n+'"]')
      return [n,row?.querySelector('summary').textContent.includes('completed') && Number(row.querySelector('pre').textContent.slice(6))]
    })
    return events.length===hi-lo+1 && events.every((n,i)=>n===lo+i)
  }
}`

async function wireSource() {
  const bundle = await Bun.build({ entrypoints: ["../web/src/wire.ts"], target: "browser" })
  return (await bundle.outputs[0].text()).split("export {")[0]
}

async function buildReloadHaltAndVolatileGuard() {
  await load()
  const build = await js("document.documentElement?.dataset.build")
  await control("restart")
  await until(`document.documentElement?.dataset.build!==${q(build)} && ${connected}`)
  // Exercise the unary latch directly too, independent of disabled UI controls.
  const proof = await run(await wireSource() + `
    const n=calls.length
    let halted=0, rejected=0
    const w=new Wire(${q(build)},()=>halted++)
    for(let i=0;i<2;i++)try{await w.call("Wait",{})}catch{rejected++}
    return [w.halted,halted,rejected,calls.length-n]`)
  check(q(proof)==="[true,1,2,1]", "unary after build mismatch " + q(proof))
  await js("attach('keep')")
  await waitFor("#uploads button")
  await control("restart")
  await waitFor("#update[open]")
  const count = await js("calls.length")
  await run(`document.dispatchEvent(new Event("visibilitychange")); $("#refresh").click(); $("#send").click()`)
  await sleep(1000)
  check(await js("calls.length") === count && await js("$('#uploads').textContent.includes('keep')"), "traffic or lost file during halt")
  await click("#reload")
  await until(connected + " && !$('#update').open && !$('#uploads button')")
}

// Reuse sanitized external exchanges, splicing only the stimuli needed for
// the fault schedule. Keep large JSON integers byte exact.
async function replays() {
  const read = async (name: string) => (await Bun.file("../testdata/transcripts/" + name + ".jsonl").text()).trim().split("\n")
  async function replace(home: string, index: number, lines: string[]) {
    const path = home + "/replay.json", config = await Bun.file(path).json()
    const fixture = home + "/web-" + index + ".jsonl"
    await Bun.write(fixture, lines.join("\n") + "\n")
    config.sessions[index] = fixture
    await Bun.write(path, q(config))
  }
  // Shift the recorded deadline forward so the live reading has not expired.
  const configPath = cfg.codex + "/replay.json", config = await Bun.file(configPath).json()
  const quota = await Bun.file(config.quota).text()
  config.quota = cfg.codex + "/quota.jsonl"
  await Bun.write(config.quota, quota.replace(/"resetsAt":[0-9]+/g, '"resetsAt":' + (Math.floor(Date.now() / 1000) + 86400)))
  await Bun.write(configPath, q(config))
  const claude = await read("claude/fault_swift")
  await replace(cfg.claude, 0, claude.map(line => line.replace("one, other", "one")))
  const codex = await read("codex/fault_swift"), questions = await read("codex/interactions")
  await replace(cfg.codex, 0, [...codex.slice(0, 11),
    ...questions.filter(line => /"id":(5|8),/.test(line)), questions.find(l => l.includes("turn/completed"))!])
  const wake = await read("claude/fault_wake"), switches = await read("claude/fault_rejected_switch")
  await replace(cfg.claude, 2, [...wake, ...switches.slice(17, 20).map(l => l.replace("$var:recover", "$var:again").replace('"7"', '"2"')),
    ...switches.slice(3, 5).map(l => l.replace('"2"', '"3"'))])
}

async function wireFaults() {
  const source = await wireSource()
  const raw = await createTab()
  await bidi("browsingContext.navigate", { context: raw, url: cfg.raw + "/", wait: "complete" })
  const outcomes = await run(source + `
    const results=[]
    for (const mode of ["stall","end","trailing"]) {
      try {await new Wire("",()=>{},"/"+mode).watchStream(new AbortController(),()=>{},200);results.push("end")}
      catch(e){results.push(e.name==="AbortError"?"abort":e.message)}
    }
    return results`, raw)
  check(q(outcomes) === q(["abort","end","trailing bytes"]), "stream faults " + q(outcomes))
  let stopped = 0
  for (let i = 0; i < 100 && stopped < 3; i++) { stopped = await control("stopped"); await sleep(15) }
  check(stopped === 3, "raw readers stopped " + stopped)
  await bidi("browsingContext.close", { context: raw })
  await run(source + `window.w=new Wire("",()=>{})`)
  const cancel = () => run(`
    const ac=new AbortController()
    let ready=false
    try{await w.watchStream(ac,f=>{if(f.snapshotReady){ready=true;ac.abort()}})}
    catch(e){if(!ready||!ac.signal.aborted)throw e}
    if(!ready)throw Error("watch never opened")`)
  const refused = async (task: string, status: number) => {
    const result = await run(`try{await ${task}}catch(e){return [e.status,e.code,e.refusalDetail?.code]}`)
    check(q(result)===q([status,"unauthenticated","REFUSAL_CODE_UNAUTHENTICATED"]), task+" "+q(result))
  }
  const watch = "w.watchStream(new AbortController(),()=>{})"
  for (let n=0; n<20; n++) {
    await cancel()
    await control("deny")
    await refused(watch, 200)
    await control("allow")
    check(await js('w.call("Lookup",{sessionId:"absent"}).catch(e=>e.refusalDetail?.code)')==="REFUSAL_CODE_NOT_FOUND", "missing refusal")
  }
  await control("deny")
  await refused('w.call("Lookup",{sessionId:"x"})', 401)
  await refused(watch, 200)
  await control("allow")
  for (let n=0; n<20; n++) {
    await cancel()
    check(await js(`(await w.call("Lookup",{sessionId:${q(seed)}})).session.sessionId`)===seed, "lookup after cancel "+n)
  }
}

async function transcriptPagingReconnectAndWireSoak() {
  await replays()
  await control("start")
  seed = await control("claude")
  await waitFor("nav button[data-id]")
  await select(seed)
  await until("range(51,550)")
  check(await js("performance.now()-pageAt") < 400, "initial paint")
  await click("#older")
  await until("range(1,550)")
  check(await js("performance.now()-pageAt") < 400, "50 older events")
  await click("#new")
  await select(seed)
  await until("range(51,550)")
  await run("window.hold='History';$('#older').click()")
  await until("!!window.release")
  await emit(...[551,552,553,554].map(n => message("event-" + n)))
  await until("range(51,554)")
  await click("#new")
  await run("release();delete window.release")
  await sleep(80)
  check(await js("seqs().length===0"), "stale older page installed")
  await select(seed)
  await until("range(55,554)")
  await control("drop")
  await until("!(" + connected + ")")
  await run("window.hold='History'")
  await emit(message("gap"))
  await control("resume")
  await until("!!window.release")
  await emit(message("queued-text", "0"))
  await emit(message("queued-text"))
  await until("count('History')>2 && " + connected)
  await sleep(80)
  await js("release()")
  await until("range(55,556)")
  check(await js("$('#turns').innerText.split('queued-text').length===2 && !$('#older').hidden && calls.some(c=>c.body.afterSeq==='554')"), "dedup or paging lost")
  await run(`const v=$('#transcript');v.scrollTop=320;window.hold='History';$('#older').click()
    v.dispatchEvent(new TouchEvent("touchstart",{touches:[new Touch({identifier:3,target:v})]}))
    window.row=$('#turns [data-seq="60"]');window.topBefore=row.getBoundingClientRect().top`)
  await until("!!window.release")
  await js("release()")
  await until("!$('#older').disabled")
  check(await js("!$('#older').hidden && row.getBoundingClientRect().top===topBefore && range(55,556)"),"paging moved held anchor")
  await js("$('#transcript').dispatchEvent(new TouchEvent('touchend'))")
  await until("range(1,556) && $('#older').hidden")
  check(await js("Math.abs(row.getBoundingClientRect().top-topBefore)<=1"),"prepend shifted anchor")
  check(await js("performance.now()-pageAt") < 400, "older prepend")
  check(await js(`[9,10,11].every(n=>$('#turns [data-seq="'+n+'"]').textContent) &&
    $('article[data-seq="12"]').innerText.includes('event-14')`), "migrated numeric role or late receipt")
  await run(`window.tool=$('#turns details[data-seq="16"]');tool.open=true
    window.nav=$('#sessions .selected');nav.focus();window.seen=[]
    new MutationObserver(()=>seen.push($('#turns article:last-child').textContent)).observe($('#turns'),{subtree:true,childList:true})`)
  const start = Date.now()
  await Promise.all(Array.from({length: 6}, async (_, i) => {
    await sleep(i*33)
    await emit(message("z",String(i)))
    await until(`seen.some(s=>/^z+$/.test(s)&&s.length>=${i+1})`)
    check(Date.now()-start-i*33<400,"partial paint "+i)
  }))
  await emit(message("zzzzzz"))
  await until("seqs().at(-1)===557")
  check(await js("seen.some(s=>/^z{1,5}$/.test(s)) && tool.isConnected && tool.open && document.activeElement.dataset.id===nav.dataset.id"),"lost work or focus")
  await wireFaults()
}

async function interactionDepthMountGuardAndFocus() {
  await js("sessionStorage.abortPrompt='once'")
  await reload()
  await until("!!$('#dock button') && seqs()[0]>5")
  check(await js("count('Watch')>=2 && calls.filter(c=>c.body.limit===1).length>=2"), "lost prompt after interrupted fetch")
  await js("delete sessionStorage.abortPrompt")
  await control("drop")
  await until("$('#dock button').disabled")
  await control("resume")
  await until("!$('#dock button').disabled")
  await run("$('#dock button').focus();mod('#dock button')")
  await sleep(450)
  check(await js("count('Answer')")===0,"permission shortcut")
  await click("#dock button")
  await waitFor("#answer")
  await click("#answer")
  check(await js("count('Answer')===1 && document.activeElement===$('#dock')"), "mount guard/focus")
  await sleep(420)
  await js("mod('#text')")
  check(await js("count('Answer')===1"), "composer stole request")
  await click("#dock input")
  await js("mod('#dock input')")
  await until("$('#dock').textContent.includes('Approve plan')")
  check(await js("!JSON.stringify(calls.filter(c=>c.name==='Answer').at(-1).body).includes('otherText')"), "empty other text")
  await sleep(420)
  await click("#dock button")
  await until("!$('#dock button') && !$('#send').disabled")
  const codex = await control("codex")
  await select(codex)
  await until("$('#answer') && seqs()[0]>560 && $('#dock').textContent.includes('which?')")
  await sleep(420)
  await click("#dock input")
  await click("#answer")
  await until("$('#dock').textContent.includes('example.test') && !$('#answer')")
  await sleep(420)
  await click("#dock button")
  await until("!$('#dock button')")
  check(await js("calls.filter(c=>c.name==='Answer').at(-1).body.answer.cancel"), "URL question cancel")
}

const draftKey = "skid:draft:__new__"
const entry = "(await out())[0]"
const rid = (name: string) => `calls.filter(c=>c.name==='${name}').at(-1).body`
const act = (label: string, context = tab) => js(`[...document.querySelectorAll('#outbox section button')].find(b=>b.textContent===${q(label)}).click()`, context)
async function waitHeld() {
  for (let i=0; i<200; i++) {
    if (await control("held")) return
    await sleep(25)
  }
  throw Error("report wasn't held")
}
async function closeSelected() {
  const n = await js("count('Close')")
  await click("#close")
  check(await js(`$('#confirm').open && count('Close')===${n} && $('#confirm').innerText.includes('newly woken')`), "unconfirmed close")
  await click("#proceed")
  await until(`count('Close')===${n+1} && calls.filter(c=>c.name==='Close').at(-1).status===200`)
}

async function draftCustodySessionStorageCrashAndWake() {
  await closeSelected()
  await click("#new")
  const b = await createTab()
  await load("new", b)
  await fill("#text", "other tab", b)
  await fill("#cwd", "relative")
  await fill("#text", "refuse me")
  await js("attach('first')")
  await waitFor("#uploads button")
  await run("await holdSend();edit('#text','newer');attach('second')")
  await until("$('#uploads').textContent.includes('second')")
  const saved = `JSON.parse(sessionStorage.getItem(${q(draftKey)}))`
  const held = await js(saved)
  await js("window.busy=false")
  check(held.claiming?.hadFiles && !held.claiming.entry.payload.attachments.length &&
    held.claiming.entry.payload.prompt==="refuse me" && held.draft.text==="newer", "claim lost before commit")
  await until(`${entry}?.status==='refused'`)
  check(await js("$('#text').value==='newer' && $('#uploads').textContent==='second ×' && count('Submit')===1"), "claim lost newer draft")
  check(await js("$('#text').value", b)==="other tab", "tab clobber")
  await reload()
  await until(`${entry}?.status==='refused' && $('#outbox section')`)
  check(await js("count('Wait')===0 && count('Submit')===0 && $('#text').value==='newer'"), "terminal refusal replay")
  await run(`$('#outbox').showPopover();$('#outbox section button').focus();edit('#text','revision')`)
  check(await js("document.activeElement===$('#outbox section button')"),"outbox lost focus")
  await run("$('#outbox').hidePopover();edit('#text','newer')")
  await run(`
    for(let n=1048576;n;n>>=1){
      try{while(true)sessionStorage.setItem('fill'+sessionStorage.length,'x'.repeat(n))}catch(e){if(e.name!=='QuotaExceededError')throw e}
    }`)
  await act("Restore")
  await until("!$('#error').hidden && /quota/i.test($('#error').textContent)")
  check(await js(`${entry}.payload.attachments[0].filename==='first' && $('#text').value==='newer'`), "quota lost outbox")
  await run("$('#error').click();attach('unsaved')")
  await waitFor("#uploads button")
  await click("#send")
  await until("!$('#error').hidden && /quota/i.test($('#error').textContent)")
  check(await js(`!count("Submit") && $("#text").value==="newer" && ${saved}.draft.text==="newer" &&
    !${saved}.claiming && $("#uploads").textContent.includes("unsaved")`),"quota claimed draft")
  await click("#uploads button")
  await fill("#text","x".repeat(1024))
  check(!await js(saved),"quota left stale draft")
  await run("for(const k of Object.keys(sessionStorage))if(k.startsWith('fill'))sessionStorage.removeItem(k)")
  await fill("#text", "newer")
  await fill("#cwd", "/keep")
  await js("attach('survivor')")
  await waitFor("#uploads button")
  await act("Restore")
  await until("$('#uploads').children.length===2 && !(await out()).length")
  check(await js(`$('#text').value==='newer\\n\\nrefuse me' && $('#cwd').value==='/keep'`), "destructive restore")
  await until("!$('#outbox section')", b)
  const reloadOffline = async (stamp = "") => {
    await run(stamp+";sessionStorage.offline='yes'")
    await bidi("browsingContext.reload",{context:tab,wait:"complete"})
    await until("!!window.release && !("+connected+")")
  }
  const online = () => run("delete sessionStorage.offline;release();delete window.release")
  held.claiming.entry.submissionId = crypto.randomUUID()
  await reloadOffline(`sessionStorage.setItem(${q(draftKey)},${q(q({claiming:held.claiming}))})`)
  check(await js("$('#text').value===''"),"editable claim while offline")
  await fill("#text","offline edit")
  check(await js(`${saved}.claiming.entry.submissionId===${q(held.claiming.entry.submissionId)}`),"offline edit erased claim")
  await online()
  await until("$('#outbox [data-status=refused]')")
  check(await js(`${entry}.reason.includes("re-attach file") && !$('#outbox section').textContent.includes("Retry") &&
    ${saved}.draft.text==='offline edit' && !${saved}.claiming && !count('Submit')`),"attachment crash retryable")
  await reloadOffline(`sessionStorage.setItem(${q(draftKey)},${q(q(held))})`)
  await until(`!${saved}.claiming && ${saved}.draft.text==='newer'`)
  await online()
  await until(connected+" && $('#outbox [data-status=refused]')")
  await act("Dismiss")
  await until("!(await out()).length")
  await fill("#cwd",cfg.repo)
  await fill("#profileKey","claude")
  await fill("#text","reply with one word ok")
  await js("holdSend()")
  const realStamp = await js(`sessionStorage.getItem(${q(draftKey)})`)
  const id = JSON.parse(realStamp).claiming.entry.submissionId
  await reloadOffline()
  check(await js(`!(await out()).length && ${saved}.claiming.hadFiles===false`), "expected text claim before commit")
  await online()
  await until(`${entry}?.status==='interrupted' && $('#outbox section')`)
  check(await js(`${entry}.submissionId===${q(id)} && !sessionStorage.getItem(${q(draftKey)})`), "mid-claim promotion")
  await js("window.hold='Submit'")
  await act("Retry")
  await until("!!window.release")
  check(await js(`${entry}.status==='sending' && ${rid("Submit")}.submissionId===${q(id)}`), "retry before commit")
  await js("window.hold='Wait'", b)
  await control("drop")
  await until("!(" + connected + ")", b)
  await control("resume")
  await until(connected, b)
  await bidi("browsingContext.close",{context:tab})
  tab=b
  await until("!!window.release && count('Wait')>0")
  const c=await createTab()
  await load("new",c)
  await until(`(await navigator.locks.query()).pending.some(l=>l.name==='skid:submit:${id}')`,c)
  await bidi("browsingContext.close",{context:b})
  tab=c
  await until(`${entry}?.status==='interrupted' && $('#outbox [data-status=interrupted]')`)
  check(await js(`${rid("Wait")}.submissionIds[0]===${q(id)}`),"lost Wait")
  const sibling=await createTab()
  await load("new",sibling)
  await js(`sessionStorage.setItem(${q(draftKey)},${q(realStamp)})`,sibling)
  await act("Retry")
  await until("location.hash!=='#new' && !$('#send').disabled && $('#turns .user') && !(await out()).length")
  check(await js(`${rid("Submit")}.submissionId===${q(id)}`), "wrong id retried")
  await bidi("browsingContext.reload",{context:sibling,wait:"complete"})
  await until(`${connected} && !sessionStorage.getItem(${q(draftKey)}) && count('Wait')===1`,sibling)
  check(await js("count('Submit')===0 && !(await out()).length",sibling),"taken replayed")
  await bidi("browsingContext.activate",{context:tab})
  await click("#rename")
  await fill("#name","renamed")
  await click("#proceed")
  await until("$('#title').textContent==='renamed'")
  const sid = await js("location.hash.slice(1)")
  const attention = await js("seqs().at(-1)")
  await closeSelected()
  check(await js(`${rid("Close")}.ackThrough`)===String(attention),"attention not observed")
  await until("!$('#send').disabled && seqs().length && seqs().at(-1)>"+attention)
  await fill("#text","wake")
  await click("#send")
  await until("!$('#send').disabled && $('#turns').textContent.includes('wake')")
  await fill("#text","still here")
  await click("#send")
  await until("!$('#stop').hidden && $('#turns').textContent.includes('still here')")
  await click("#stop")
  await until("count('Cancel')===1 && !$('#send').disabled && $('#turns').textContent.includes('Stopped')")
  check(await js(`${rid("Cancel")}.turnId && ${rid("Cancel")}.sessionId===${q(sid)}`),"active stop")
  await run(`edit('#text','fail');$('#model').add(new Option('missing'));edit('#model','missing')`)
  await reload()
  await control("hold")
  await click("#send")
  await waitHeld()
  await closeSelected()
  await until(`${entry}?.status==='unconfirmed_exited'`)
  await control("release")
  await until(`${entry}?.status==='refused' && $('#outbox [data-status=refused]')`)
  await until("$('#outbox [data-status=refused]')",sibling)
  await act("Dismiss",sibling)
  await until("!$('#outbox section')")
  await bidi("browsingContext.close",{context:sibling})
  await click("#new")
  await fill("#cwd",cfg.repo)
  await fill("#profileKey","claude")
  await fill("#text","must not enter stdin")
  await control("hold")
  await click("#send")
  await waitHeld()
  await until("!$('#stop').hidden")
  await click("#stop")
  await until("count('Close')===2")
  check(await js(`!${rid("Close")}.ackThrough && count('Cancel')===0`),"birth stop")
  await sleep(160)
  await control("release")
  await until("$('#outbox [data-status=refused]')")
  await act("Dismiss")
  await until("!(await out()).length")
  await click("#new")
  await fill("#cwd",cfg.repo)
  await fill("#profileKey","codex")
  await js("attach('file',12*1024*1024)")
  await waitFor("#uploads button")
  await click("#send")
  await until("$('#outbox [data-status=refused]')")
  check(await js(`${entry}.reason.includes('rejected initial attachment') && ${entry}.payload.attachments[0].data.length===12582912`),"12 MiB upload")
  await act("Dismiss")
  await until("!(await out()).length")
  await click("#new")
  await fill("#cwd",cfg.repo+"/missing-<img src=x onerror=window.pwn=5>")
  await fill("#text","missing directory")
  await click("#send")
  await until("$('#outbox [data-status=refused]') && location.hash!=='#new' && !$('#send').disabled")
  await until("$('#outbox section').textContent.includes('window.pwn=5') && $('#turns').textContent.includes('window.pwn=5')")
  check(await js("!window.pwn && !document.querySelector('main img,main [onerror]')"), "exit/refusal markup")
  await closeSelected()
  await act("Dismiss")
  await until("!(await out()).length")
  await select(seed)
  await waitFor("#turns article")
}

async function keys(...values: string[]) {
  const actions = [...values.map(value=>({type:"keyDown",value})), ...values.reverse().map(value=>({type:"keyUp",value}))]
  await bidi("input.performActions",{context:tab,actions:[{type:"key",id:"keys",actions}]})
}
async function copy(selection: string) {
  await run(`const r=document.createRange();${selection}
    getSelection().removeAllRanges();getSelection().addRange(r)`)
  await keys("\uE009","c")
  return js("navigator.clipboard.readText()")
}
async function xssInertnessRaggedTableBudgetAndCopy() {
  const attack = "<script>window.pwn=1</script><img src=x onerror=window.pwn=2> [bad](javascript:alert) [ok](https://example.test)"
  await emit(message(attack),{message:{role:"MESSAGE_ROLE_THOUGHT",text:attack}},
    {toolCall:{toolName:attack,summary:attack}},{error:{message:attack}},{titleUpdated:{title:attack}},
    {interactionOpened:{providerRequestId:"xss",isBlocking:true,planExit:{planMarkdown:attack}}})
  await until("$('#dock').textContent.includes('window.pwn') && $('#title').textContent.includes('window.pwn') && $('#turns .work') && $('#turns a') && $('#dock a')")
  check(await js(`!window.pwn && !document.querySelector('body script,body img:not([src="/icon.svg"]),[onerror],a[href^="javascript:"]') &&
    $('#turns a').href==='https://example.test/' && $('#dock a').href==='https://example.test/'`),"active markup")
  const ragged = "h|".repeat(16384) + "\n" + "---|".repeat(16384) + "\n1".repeat(16384)
  const started = await js("performance.now()")
  await emit(message(ragged))
  await until("$('.md-raw-table')?.offsetHeight>0")
  check(await js("performance.now()")-started < 400,"ragged DOM paint")
  const raw = await copy("r.selectNodeContents($('.md-raw-table'))")
  check(raw.length===65535 && raw==="h\t".repeat(16383)+"h"+"\n1".repeat(16384),"ragged copy " + raw.length)
  await emit(message("|a|b|c|\n|---|---|---|\n|left|middle|right|\n  ~~~python\n  print(2**3 + 4**5)\n  ~~~~"))
  await waitFor("#turns article:last-child tr:last-child td")
  const row = await copy(`const tr=$('#turns article:last-child tr:last-child')
    r.setStart(tr.cells[0].firstChild,2);r.setEnd(tr.cells[2].firstChild,2)`)
  check(row==="ft\tmiddle\tri","partial row " + q(row))
  check(await copy("r.selectNodeContents($('#turns article:last-child pre'))")==="print(2**3 + 4**5)", "indented fence copy")
  await emit(message("```\nline one\n\nline three\n```"))
  await waitFor("#turns article:last-child pre:only-child")
  const code = await copy("r.selectNodeContents($('#turns article:last-child'))")
  check(code==="line one\n\nline three","code copy " + q(code))
  await emit(message("a|b\n---|---\nc|d\n|\ne|f"))
  await waitFor("#turns article:last-child table")
  const whole = await copy("r.selectNodeContents($('#turns article:last-child table'))")
  check(whole==="a\tb\nc\td\n\ne\tf","empty row "+q(whole))
  await run(`getSelection().removeAllRanges()
    for(const td of document.querySelectorAll('#turns article:last-child td'))if(td.textContent){
      const r=document.createRange();r.selectNode(td);getSelection().addRange(r)
    }`)
  check(await js("getSelection().rangeCount===4"),"multi-range setup")
  await keys("\uE009","c")
  check(await js("navigator.clipboard.readText()")==="c\td\ne\tf","multi-range copy")
  const literal="line one\n\n[x](https://example.test)"
  await emit(message("~~~\n"+literal+"\n~~~"))
  await waitFor("#turns article:last-child pre")
  check(await copy("r.selectNodeContents($('#turns article:last-child'))")===literal,"tilde fence copy")
  await js("$('#transcript').focus()")
  await keys("\uE009","a")
  await keys("\uE009","c")
  const all = await js("navigator.clipboard.readText()")
  check(all.includes(literal) && all.includes(whole) && !/Thought|Load older|Jump to latest|need you/.test(all),"select-all chrome")
  await click("#refresh")
  await waitFor("#files button")
  check(await js("$('#files').textContent.includes('topic-<script>') && $('#files').textContent.includes('window.pwn=4') && !$('#files img')"),"branch/path markup")
  await js("[...document.querySelectorAll('#files button')].find(b=>b.textContent==='file').click()")
  await waitFor("#patch .add")
  check(await js("$('#jump').hidden"),"jump over patch")
  check(await js("getComputedStyle($('#patch code')).whiteSpace==='pre-wrap'"),"wrapped diff")
  check(await js("$('#patch').textContent.includes('window.pwn=3') && !$('#patch img') && !window.pwn"),"patch markup")
  const patch = await copy("r.selectNodeContents($('#patch'))")
  check(patch.includes("\n-base\n+modified")&&!/^\d/m.test(patch),"patch copy "+q(patch))
  await bidi("browsingContext.traverseHistory",{context:tab,delta:-1})
  await until("$('#patch').hidden && !$('#transcript').hidden")
}

async function viewport(width:number) {
  await bidi("browsingContext.setViewport",{context:tab,viewport:{width,height:850}})
  await until(`innerWidth===${width}`)
}
async function scrollTouchFreezeJumpPillAndLayouts() {
  await run(`
    const view=$('#transcript')
    view.scrollTop=1200
    view.dispatchEvent(new TouchEvent("touchstart",{touches:[new Touch({identifier:1,target:view,clientX:20,clientY:120})]}))
    window.anchor=$('#turns article:nth-child(40)').getBoundingClientRect().top`)
  await sleep(200)
  await emit(message("frozen-marker"))
  await sleep(190)
  check(await js(`!$('#turns').textContent.includes('frozen-marker') && $('#turns article:nth-child(40)').getBoundingClientRect().top===anchor`),"touch hold moved")
  await js("$('#transcript').dispatchEvent(new TouchEvent('touchend'))")
  await until("!$('#jump').hidden && $('#turns').textContent.includes('frozen-marker')")
  check(await js("$('#turns article:nth-child(40)').getBoundingClientRect().top===anchor"),"lost anchor")
  await click("#jump")
  await until("$('#jump').hidden && Math.abs($('#transcript').scrollHeight-$('#transcript').clientHeight-$('#transcript').scrollTop)<=1")
  await viewport(1280)
  check(await js("$('#sidebar').offsetWidth && $('#inspector').offsetWidth && $('main').offsetWidth"),"three panes")
  check(await js(`/^\\d+ need you$/.test($('#need').textContent) && document.title==='('+parseInt($('#need').textContent)+') skid'
    && parseInt(document.title.slice(1))>0 && /\\d+ finished · [1-9]\\d* failed/.test($('#sessions').textContent)`),
    "triage "+await js("$('#sessions').textContent"))
  check(await js("!$('#finished-').open"),"settled sessions expanded by live selection")
  await click("#usageButton")
  check(await js("$('#ledger').matches(':popover-open') && $('#ledger').textContent.includes('% left')"),"usage ledger")
  await keys("\uE00C")
  await viewport(960)
  check(await js("$('#sidebar').offsetWidth && !$('#inspector').offsetWidth"),"two panes")
  await viewport(390)
  check(await js(`!$('#sidebar').offsetWidth && !$('#inspector').offsetWidth && $('#need').offsetWidth &&
    $('#unsent').offsetWidth && $('main').scrollWidth<=390 && $('#send').offsetHeight>=44 &&
    parseFloat(getComputedStyle($('#text')).fontSize)>=16`),"mobile layout")
  await click("#browse")
  await click("#new")
  await until("location.hash==='#new'")
  await bidi("browsingContext.traverseHistory",{context:tab,delta:-1})
  await until(`location.hash==='#${seed}'`)
  await click("#inspect")
  await click("#rename")
  await keys("\uE00C")
  await until("!$('#confirm').open")
  check(await js("$('#inspector').offsetWidth && document.body.dataset.drawer==='inspector'"),"dialog escape propagated")
  await viewport(1280)
  check(await js(`matchMedia('(pointer: coarse)').matches && $('#dock a') && [...document.querySelectorAll('button,input,select,textarea,summary,#turns a,#dock a')]
    .filter(el=>el.getClientRects().length).every(el=>el.offsetHeight>=44 && el.offsetWidth>=44 &&
    (!el.matches('input,select,textarea')||parseFloat(getComputedStyle(el).fontSize)>=16))`),"coarse targets")
}

await new Promise<void>((resolve, reject) => { socket.onopen=()=>resolve();socket.onerror=reject })
try {
  const { capabilities } = await bidi("session.new", { capabilities: {} })
  check(capabilities.browserVersion.startsWith("161."), "expected Firefox 161")
  await bidi("session.subscribe", { events: ["log.entryAdded"] })
  await bidi("script.addPreloadScript", { functionDeclaration: preload })
  tab = (await bidi("browsingContext.getTree")).contexts[0].context
  for (const test of [buildReloadHaltAndVolatileGuard, transcriptPagingReconnectAndWireSoak,
      interactionDepthMountGuardAndFocus, draftCustodySessionStorageCrashAndWake,
      xssInertnessRaggedTableBudgetAndCopy, scrollTouchFreezeJumpPillAndLayouts]) {
    await test()
    check(!errors.length, errors.join("\n"))
    console.log("PASS " + test.name)
  }
} finally {
  if (errors.length) console.log(errors.join("\n"))
  await bidi("browser.close").catch(() => {})
  socket.close()
}
export {}
