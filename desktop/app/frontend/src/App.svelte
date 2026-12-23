<script lang="ts">
 import {onMount, tick} from 'svelte'
 import {sessionsOf} from './lib/graph'
 import Canvas from './lib/canvas/Canvas.svelte'
 import {roots} from './lib/canvas/select'
 import Sidebar from './lib/Sidebar.svelte'
 import Selection from './lib/Selection.svelte'
 import CommandPalette from './lib/CommandPalette.svelte'
 import {liveHarnesses, type Entry} from './lib/palette'
 import type {WorkflowChoice} from './lib/workflow'
 import NewSession from './lib/NewSession.svelte'
 import Spend from './lib/Spend.svelte'
 import Settings from './lib/Settings.svelte'
 import Welcome from './lib/Welcome.svelte'
 import Shortcuts from './lib/Shortcuts.svelte'
 import Terminal from './lib/terminal/Terminal.svelte'
 import {request,graphOf,type Workspace,type LiveSession} from './lib/workspace'
 import {configureTerminal} from './lib/theme'
 let snapshot=$state<Workspace>({cursor:-1,nodes:[],edges:[],attempts:[]})
 let sessions=$state<LiveSession[]>([])
 let graph=$derived(graphOf(snapshot,sessions)), selection=$state<string[]>([])
 let selected=$derived(selection.length===1?selection[0]:undefined)
 let term=$state<{id:string;nodeId?:string;title:string;agent:string;history?:boolean}>(),creating=$state(false),settingsOpen=$state(false),shortcutsOpen=$state(false),error=$state('')
 const welcomeSeenKey = 'flows.welcome.seen'
 let welcomeOpen = $state(false)
 onMount(() => {
   try { welcomeOpen = !localStorage.getItem(welcomeSeenKey) }
   catch { welcomeOpen = true }
 })
 function dismissWelcome() {
   welcomeOpen = false
   try { localStorage.setItem(welcomeSeenKey, '1') } catch {}
 }
 let canvasView:ReturnType<typeof Canvas>
 let analyticsOpen=$state(false)
 let paletteOpen=$state(false)
 let initialWorkflow=$state<WorkflowChoice>()
 let attention = $state(new Set<string>())
 let harnesses=$derived(paletteOpen ? liveHarnesses(snapshot,sessions,attention) : [])
 let returnFocus:HTMLElement|null=null
 function dismissPalette(){
   paletteOpen=false
   tick().then(()=>{if(returnFocus?.isConnected && returnFocus!==document.body)returnFocus.focus();else document.querySelector<HTMLCanvasElement>('.canvas canvas')?.focus()})
 }
 function chooseCommand(entry:Entry){
   if(entry.kind==='harness'){
     const current=harnesses.find(row=>row.kind==='harness' && row.id===entry.id && row.attempt===entry.attempt)
     if(!current)return
     selection=[entry.id]
     markChatSeen(entry.id)
     void tick().then(()=>canvasView.centerNode(entry.id))
     term={id:entry.attempt,nodeId:entry.id,title:entry.title,agent:entry.agent}
   }else if(entry.kind==='settings') settingsOpen=true
   else if(entry.kind==='analytics') analyticsOpen=true
   else if(entry.kind==='help') shortcutsOpen=true
   else if(entry.kind==='new'||entry.kind==='workflow'){
     initialWorkflow=entry.kind==='workflow'?entry:undefined
     creating=true
   }
   paletteOpen=false
 }
 function closeLauncher(){creating=false;initialWorkflow=undefined}
 const seenTurns = new Map<string, number>()
 function markChatSeen(nodeId?: string) {
   if (!nodeId) return
   const turn = graph.nodes.get(nodeId)?.waitingTurn ?? 0
   if (turn > (seenTurns.get(nodeId) ?? 0)) seenTurns.set(nodeId, turn)
   if (attention.has(nodeId)) {
     const next = new Set(attention)
     next.delete(nodeId)
     attention = next
   }
 }
 function receive(state: {workspace:Workspace;sessions:LiveSession[]}) {
   const previous = new Map((snapshot.nodes ?? []).map(n => [n.id,n.status]))
   const nodes = state.workspace.nodes ?? []
   const present = new Set(nodes.map(n => n.id))
   for (const id of [...seenTurns.keys()]) {
     if (!present.has(id)) seenTurns.delete(id)
   }
   const attempts = state.workspace.attempts ?? []
   const latestAttempt = new Map<string, typeof attempts[number]>()
   for (const a of attempts) {
     if (a.number > (latestAttempt.get(a.node_id)?.number ?? -1)) latestAttempt.set(a.node_id, a)
   }
   const liveByAttempt = new Map((state.sessions ?? []).filter(s => s.status === 'running').map(s => [s.attempt_id, s]))
   const next = new Set([...attention].filter(id => present.has(id)))
   for (const node of nodes) {
     if (node.status === 'waiting_for_input') {
       if (snapshot.cursor >= 0 && node.id !== selected && previous.get(node.id) !== node.status) next.add(node.id)
       continue
     }
     if (node.status === 'running') {
       const attemptID = node.attempt_id || latestAttempt.get(node.id)?.id
       const ls = attemptID ? liveByAttempt.get(attemptID) : undefined
       if (ls?.activity === 'waiting') {
         const turn = ls.waiting_turn ?? 0
         if (term?.nodeId === node.id) {
           if (turn > (seenTurns.get(node.id) ?? 0)) seenTurns.set(node.id, turn)
           next.delete(node.id)
         } else if (turn > (seenTurns.get(node.id) ?? 0)) {
           next.add(node.id)
         } else {
           next.delete(node.id)
         }
       } else if (ls?.activity === 'working') {
         next.delete(node.id)
       }
       continue
     }
     next.delete(node.id)
   }
   attention = next
   if (selection.some(id => !present.has(id))) selection = selection.filter(id => present.has(id))
   snapshot = state.workspace
   sessions = state.sessions ?? []
 }
 $effect(() => {
   if (selected && attention.has(selected) && graph.nodes.get(selected)?.status === 'waiting_for_input') {
     const next = new Set(attention)
     next.delete(selected)
     attention = next
   }
 })
 let removing=$state<{ids:string[];title:string;under:number;error?:string}>(),removeBusy=$state(false)
 function attach(id:string) {
   const live = sessionsOf(graph, id).filter(s => s.exit == null && s.attempt).at(-1)
   if (live?.attempt) {
     markChatSeen(id)
     term = {id:live.attempt, nodeId:id, title:graph.nodes.get(id)?.title ?? id, agent:live.agent}
   }
 }
 function inspect(attempt:string,agent:string){term={id:attempt,title:graph.nodes.get(selected??'')?.title??'Session output',agent,history:true}}
 function closeTerminal(){markChatSeen(term?.nodeId);term=undefined;requestAnimationFrame(()=>document.querySelector<HTMLCanvasElement>('.canvas canvas')?.focus())}
 function finishedGraphRoots(){
   return roots(graph,[...graph.nodes.keys()]).filter(root=>{
     const pending=[root]
     const seen=new Set<string>()
     while(pending.length){
       const id=pending.pop()!
       if(seen.has(id))continue
       seen.add(id)
       const node=graph.nodes.get(id)
       if(!node||!['succeeded','skipped'].includes(node.status??''))return false
       for(const child of graph.nodes.values())if(child.parent===id)pending.push(child.id)
     }
     return seen.size>0
   })
 }
 function removeFinishedGraphs(){
   const ids=finishedGraphRoots()
   if(!ids.length)return
   askRemove(ids)
   if(removing)removing={...removing,title:`${ids.length} finished graph${ids.length===1?'':'s'}`}
 }
 function shortcut(e:KeyboardEvent) {
   const target=e.target instanceof HTMLElement?e.target:undefined
   if (e.defaultPrevented || target?.closest('input, textarea, select, [contenteditable="true"]')) return
   if (!e.metaKey && !e.ctrlKey && !e.altKey && (e.key === '?' || (e.key === '/' && e.shiftKey)) && !term && !creating && !removing && !document.querySelector('[role="dialog"], dialog[open]')) {
     e.preventDefault()
     shortcutsOpen = true
     return
   }
   if (e.shiftKey && !e.metaKey && !e.ctrlKey && !e.altKey && e.key.toLowerCase() === 'r') {
     if (term || creating || removing || document.querySelector('[role="dialog"], dialog[open]')) return
     const rename = document.querySelector<HTMLButtonElement>('button[aria-keyshortcuts="Shift+R"]:enabled')
     if (rename) {
       e.preventDefault()
       if (!e.repeat) rename.click()
     }
     return
   }
   if (!e.metaKey || e.defaultPrevented || term || creating || removing || document.querySelector('[role="dialog"], dialog[open]')) return
   if (e.key.toLowerCase()==='k' && !e.shiftKey && !e.altKey && !e.ctrlKey) {
     e.preventDefault()
     if(!e.repeat){returnFocus=document.activeElement as HTMLElement;paletteOpen=true}
     return
   }
   if (e.key === '.') settingsOpen = true
   else if (e.key.toLowerCase() === 'n') creating = true
   else if (e.key.toLowerCase() === 'x') { e.preventDefault(); removeFinishedGraphs(); return }
   else if (e.key === 'Enter' && selected && !(e.target instanceof HTMLElement && e.target.closest('input, textarea, select, [contenteditable]'))) attach(selected)
   else return
   e.preventDefault()
 }
 function askRemove(ids:string[]){const top=roots(graph,ids.filter(id=>graph.nodes.has(id)));if(!top.length)return;const walk=(id:string):number=>{const kids=[...graph.nodes.values()].filter(n=>n.parent===id);return kids.reduce((n,k)=>n+1+walk(k.id),0)};const node=graph.nodes.get(top[0])!;removing={ids:top,title:top.length===1?node.title||node.id:`${top.length} nodes`,under:top.reduce((n,id)=>n+walk(id),0)}}
 async function removeNodes(){if(!removing||removeBusy)return;removeBusy=true;const current=removing;try{await Promise.all(current.ids.map(id=>request('removeNode',id)));selection=[];term=undefined;removing=undefined}catch(e){removing={...current,error:String(e)}}finally{removeBusy=false}}
 function focus(el:HTMLElement){el.focus()}
 onMount(()=>{request<{terminal:{font_family:string;font_size:number;opacity:number;blur:boolean}}>('settings').then(s=>configureTerminal(s.terminal)).catch(()=>{});const offSnapshot=window.runtime.EventsOn('flows:snapshot',receive);const offConnection=window.runtime.EventsOn('flows:connection',(state:{ok:boolean;error?:string})=>{error=state.ok?'':state.error??'daemon is unavailable'});window.go.main.App.Follow();return()=>{offSnapshot();offConnection()}})
</script>
<svelte:window onkeydowncapture={shortcut}/>
<div class="app">{#if error}<div class="banner">The daemon does not answer: {error}. Retrying…</div>{/if}
<header class="top"><span class="brand mono">flows</span><span class="grow"></span><Spend bind:chart={analyticsOpen}/><button class="quiet shortcuts-toggle" aria-label="Keyboard shortcuts" title="Keyboard shortcuts (?)" onclick={()=>shortcutsOpen=true}>?</button><Settings bind:open={settingsOpen} onrepair={(node,attempt)=>{selection=[node];term={id:attempt,title:'Repair package import',agent:'Agent'}}} onwelcome={()=>{settingsOpen=false;welcomeOpen=true}}/><button class="primary" onclick={()=>creating=true}>New session <span class="kbd">⌘N</span></button></header>
<div class="main"><div class="canvas"><Canvas bind:this={canvasView} {graph} {attention} bind:selection onopen={attach} onremove={askRemove}/></div>
{#if selected&&graph.nodes.has(selected)}<Sidebar {graph} {selected} onattach={attach} oninspect={inspect} onremove={id=>askRemove([id])} onselect={id=>selection=[id]} onchooseworkflow={()=>creating=true}/>
{:else if selection.length>1}<Selection {graph} ids={selection} onpick={id=>selection=[id]} onremove={askRemove}/>{/if}</div>
{#if term}{#key term.id}<Terminal sessionId={term.id} title={term.title} agent={term.agent} history={term.history??false} onclose={closeTerminal}/>{/key}{/if}
{#if welcomeOpen}<Welcome onclose={dismissWelcome} onstart={()=>{dismissWelcome();creating=true}}/>{/if}
{#if paletteOpen}<CommandPalette {harnesses} onchoose={chooseCommand} onclose={dismissPalette}/>{/if}
{#if creating}<NewSession {initialWorkflow} started={(id:string)=>{selection=[id];closeLauncher()}} close={closeLauncher}/>{/if}
{#if shortcutsOpen}<Shortcuts onclose={()=>shortcutsOpen=false}/>{/if}
{#if removing}<div class="overlay" role="dialog" aria-label="Remove" tabindex="-1" onkeydown={e=>{if(e.key==='Escape'&&!removeBusy){e.preventDefault();removing=undefined}}}><form class="confirm" onsubmit={e=>{e.preventDefault();removeNodes()}}>
 <p>Remove <b>{removing.title}</b>{removing.under?` and ${removing.under} descendant${removing.under===1?'':'s'}`:''}?</p>
 <p class="hint">This permanently removes the selected nodes and their execution history. Active sessions are stopped first; log files stay on disk.</p>
 {#if removing.error}<p class="error">{removing.error}</p>{/if}
 <div class="buttons"><button type="button" disabled={removeBusy} onclick={()=>removing=undefined}>Cancel</button><button class="primary" disabled={removeBusy} use:focus>{removeBusy?'Removing…':'Remove'}</button></div>
 </form></div>{/if}
<footer>{graph.nodes.size} nodes · drag to select · drag a node to move it · two-finger pan · pinch to zoom · double-click a node to open its terminal</footer>
</div>

<style>
  .app { display: flex; flex-direction: column; height: 100vh; }
  .top { display: flex; gap: 8px; align-items: center; padding: 8px 8px 0 8px; --wails-draggable: drag; }
  .top > button { --wails-draggable: no-drag; }
  .grow { flex: 1; }
  .brand { font-weight: 600; letter-spacing: 0.08em; text-transform: uppercase; color: var(--accent); font-size: 12px;
    padding: 0 8px 0 82px; }
  .kbd { opacity: 0.6; margin-left: 6px; font-size: 11px; }
  .shortcuts-toggle { width: 30px; padding: 0; justify-content: center; font-size: 14px; }
  .main { flex: 1; min-height: 0; display: flex; gap: var(--workspace-panel-space); padding: var(--workspace-panel-space); }
  .canvas { flex: 1; min-width: 0; overflow: hidden; border-radius: var(--radius);
    border: 1px solid var(--border-subtle); background: color-mix(in srgb, var(--bg-solid) 60%, transparent); }
  .banner { margin: 8px 8px 0; padding: 6px 12px; border-radius: var(--radius); font: 12px var(--mono);
    color: var(--state-blocked); border: 1px solid color-mix(in srgb, var(--state-blocked) 40%, transparent);
    background: color-mix(in srgb, var(--state-blocked) 8%, transparent); }
  .overlay { position: fixed; inset: 0; z-index: 20; display: flex; align-items: center; justify-content: center;
    background: color-mix(in srgb, var(--bg-solid) 55%, transparent); backdrop-filter: blur(6px); }
  .confirm { width: 420px; padding: 18px; background: var(--elevated); border: 1px solid var(--border); border-radius: var(--radius);
    font-size: 13px; display: flex; flex-direction: column; gap: 8px; }
  .confirm b { font-weight: 600; overflow-wrap: anywhere; }
  .confirm .hint { color: var(--text-3); font-size: 12px; }
  .confirm .error { color: var(--danger); font: 12px var(--mono); }
  .confirm .buttons { display: flex; justify-content: flex-end; gap: 8px; margin-top: 6px; }
  footer { font: 11px var(--mono); color: var(--text-3); padding: 0 12px 8px; letter-spacing: 0.02em; }
</style>
