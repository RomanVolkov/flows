<script lang="ts">
 import type {Graph,Node} from './graph'
 import {request, type PendingQuestion, type PendingNotification, type RunWorkflowResponse} from './workspace'
 import {copy} from './copy'
 import TotalsView from './TotalsView.svelte'
 import Preview from './Preview.svelte'
 import {Totals as fetchTotals} from './usage-api'
 import type {Totals} from './usage'
 import {autoRenameNode,renameStates} from './rename-state'
 let {graph,selected,onattach,oninspect,onremove,onselect,onchooseworkflow}:{graph:Graph;selected:string;onattach:(id:string)=>void;oninspect:(attempt:string,agent:string)=>void;onremove:(id:string)=>void;onselect?:(id:string)=>void;onchooseworkflow?:()=>void}=$props()
 const node=$derived(graph.nodes.get(selected))
 const renameState=$derived($renameStates[selected]??{busy:false})
 const outputText=$derived(typeof node?.outputs?.summary==='string'?node.outputs.summary:undefined)
 let totals=$state<Totals>(), error=$state(''), busy=$state(false)
 let question=$state<PendingQuestion>(), answer=$state('')
 let retryRequestID=$state(''), retryForRun=$state(''), retryMissingVersion=$state('')
 const approval=$derived(question?.options?.length===2&&question.options.includes('approve')&&question.options.includes('reject'))
 const sessions=$derived([...graph.sessions.values()].filter(s=>s.node===selected).sort((a,b)=>a.started.localeCompare(b.started)))
 const live=$derived(sessions.some(s=>s.exit==null))
 const stoppable=$derived(live||node?.state==='running'||node?.state==='blocked')
 const resumable=$derived(node?.kind==='session'&&!node.parent&&(node.state==='stopped'||node.label?.includes('interrupted')||node.label?.includes('failed')))
 const workflowRoot=$derived.by(()=>{
  if(!node?.runId)return undefined
  let cur:Node|undefined=node
  let root:Node|undefined=node.kind==='group'?node:undefined
  const seen=new Set<string>()
  while(cur?.parent&&!seen.has(cur.parent)){
   seen.add(cur.parent)
   const parent=graph.nodes.get(cur.parent)
   if(!parent||parent.runId!==node.runId)break
   if(parent.kind==='group')root=parent
   cur=parent
  }
  return root
 })
 const affectedSteps=$derived.by(()=>{
  if(!workflowRoot?.runId)return [] as Node[]
  return [...graph.nodes.values()].filter(n=>n.runId===workflowRoot.runId&&n.id!==workflowRoot.id&&(n.status==='interrupted'||n.status==='failed'))
 })
 const awaitingResult=$derived(live&&node?.kind==='session'&&!!node?.parent&&!!node?.detail?.includes('Awaiting required workflow result'))
 const workflowInterrupted=$derived(!!workflowRoot?.runId&&(workflowRoot.status==='interrupted'||node?.status==='interrupted'))
 async function stop(){
  busy=true;error=''
  try{await request('stopNode',selected)}catch(e){error=String(e)}finally{busy=false}
 }
 async function resume(){busy=true;error='';try{await request('resumeNode',selected)}catch(e){error=String(e)}finally{busy=false}}
 async function retryWorkflow(){
  const priorRunID=workflowRoot?.runId
  if(!priorRunID||busy)return
  if(retryForRun!==priorRunID||!retryRequestID){retryForRun=priorRunID;retryRequestID=crypto.randomUUID()}
  busy=true;error='';retryMissingVersion=''
  try{
   const res=await request<RunWorkflowResponse>('retryWorkflow',JSON.stringify({request_id:retryRequestID,prior_run_id:priorRunID}))
   retryRequestID='';retryForRun=''
   if(res?.node_id)onselect?.(res.node_id)
  }catch(e){
   const msg=String(e)
   if(msg.includes('pinned_artifacts_unavailable')||msg.includes('Select another workflow version')||msg.includes('required artifacts are unavailable')){
    retryMissingVersion=msg
   }else{
    error=msg
   }
  }finally{busy=false}
 }
 async function autoRename(){if(busy||renameState.busy)return;error='';await autoRenameNode(selected)}
 async function answerQuestion(value:string){
  if(!question||busy||!value.trim())return
  const id=question.id
  busy=true;error=''
  try{
   await request('answerQuestion',JSON.stringify({id,answer:value.trim()}))
   if(question?.id===id)question=undefined
  }catch(e){error=String(e)}finally{busy=false}
 }
 $effect(()=>{
  const runId=workflowRoot?.runId??''
  if(runId!==retryForRun){retryRequestID='';retryForRun=runId;retryMissingVersion=''}
 })
 $effect(()=>{
  const id=node?.questionId
  const nodeId=selected
  let gone=false
  question=undefined;answer='';error=''
  if(!id)return
  void request<PendingNotification[]>('notifications').then(notifications=>{
   if(!gone)question=notifications.find(n=>n.node_id===nodeId&&n.question?.id===id)?.question
  }).catch(e=>{if(!gone)error=String(e)})
  return()=>{gone=true}
 })
 $effect(()=>{const id=selected;let gone=false;totals=undefined;fetchTotals('',id).then(t=>{if(!gone)totals=t},e=>{if(!gone)error=String(e)});return()=>{gone=true}})
</script>
<aside>{#if node}
 <header><span class="dot" style:background="var(--state-{node.state})"></span><h2>{node.title||node.id}</h2>{#if node.kind==='session'&&sessions.some(s=>s.attempt)}<button class="rename" aria-label="Auto rename with harness" title="Auto rename with harness (Shift+R)" aria-keyshortcuts="Shift+R" disabled={busy||renameState.busy} onclick={autoRename}><span aria-hidden="true">✦</span> {renameState.busy?'Naming…':'Auto rename'}</button>{/if}</header>
 <p class="state mono">{node.state}{node.label?` · ${node.label}`:''}</p>
 <dl><dt class="label">kind</dt><dd class="mono">{node.kind}</dd>{#if node.flow}<dt class="label">workflow</dt><dd class="mono" use:copy>{node.flow}</dd>{/if}<dt class="label">id</dt><dd class="mono" use:copy>{node.id}</dd></dl>
 {#if node.detail}<pre class="block">{node.detail}</pre>{/if}
 {#if awaitingResult}
  <section class="recovery" aria-label="Pending workflow result">
   <h3 class="label">Pending required result</h3>
   <p>This live session has not submitted its required workflow output yet. Open the terminal to check progress or stop the step to cancel.</p>
  </section>
 {/if}
 {#if workflowInterrupted && workflowRoot?.runId}
  <section class="recovery" aria-label="Workflow recovery">
   <h3 class="label">Workflow interrupted</h3>
   {#if affectedSteps.length}
    <p class="mono">Affected {affectedSteps.length===1?'step':'steps'}: {affectedSteps.map(s=>s.title||s.id).join(', ')}</p>
   {/if}
   <p>Retrying starts a new workflow run using the original pinned definition and inputs. This repeats the whole run, including successful steps with side effects.</p>
   {#if retryMissingVersion}
    <p class="error" role="alert">{retryMissingVersion}</p>
    <div class="question-actions"><button class="primary" onclick={()=>onchooseworkflow?.()}>Select another workflow version</button></div>
   {:else}
    <div class="question-actions"><button class="primary" disabled={busy} onclick={retryWorkflow}>Retry whole workflow</button></div>
   {/if}
  </section>
 {/if}
 {#if node.kind!=='session'&&outputText}<section aria-label="Node output"><h3 class="label">Output</h3><pre class="block output">{outputText}</pre></section>{/if}
 {#if question}
  <section class="question" aria-label="Workflow question">
   <h3 class="label">{approval?'Approval requested':'Input requested'}</h3>
   <p>{question.prompt}</p>
   {#if approval}
    <div class="question-actions"><button disabled={busy} onclick={()=>answerQuestion('reject')}>Reject</button><button class="primary" disabled={busy} onclick={()=>answerQuestion('approve')}>Approve</button></div>
   {:else if question.options?.length}
    <div class="question-actions">{#each question.options as option}<button disabled={busy} onclick={()=>answerQuestion(option)}>{option}</button>{/each}</div>
   {:else}
    <form class="question-actions" onsubmit={e=>{e.preventDefault();void answerQuestion(answer)}}>
     <input aria-label="Answer" bind:value={answer}/><button class="primary" disabled={busy||!answer.trim()}>Answer</button>
    </form>
   {/if}
  </section>
 {/if}
 {#each graph.edges.filter(e=>e.from===node.id||e.to===node.id) as edge}
  <p class="edge mono" use:copy={edge.to===node.id?edge.from:edge.to}>{edge.to===node.id?`← waits for ${edge.from}`:`→ needed by ${edge.to}`}{edge.reason?` · ${edge.reason}`:''}</p>
 {/each}
 <div class="buttons">
  {#if live}<button class="primary" onclick={()=>onattach(node.id)}>Terminal</button>{/if}
  {#if stoppable}<button disabled={busy} onclick={stop}>Stop</button>{/if}
  {#if resumable}<button class="primary" disabled={busy} onclick={resume}>Resume</button>{/if}
  <button disabled={busy} onclick={()=>onremove(node.id)}>Remove</button>
 </div>
 {#if sessions.length}<h3 class="label">Sessions</h3>
  <ul class="sessions">{#each sessions as s}<li class="mono" use:copy={s.id}>{s.agent} · {s.mode} · {s.exit==null?'running':`exit ${s.exit}`}</li>{/each}</ul>
  {#if sessions[sessions.length-1].attempt}<h3 class="label">Screen</h3>{#key sessions.at(-1)!.attempt + ":" + (sessions.at(-1)!.exit == null)}<Preview attempt={sessions.at(-1)!.attempt!} live={sessions.at(-1)!.exit==null} onopen={sessions.at(-1)!.exit == null ? ()=>onattach(selected) : ()=>oninspect(sessions.at(-1)!.attempt!,sessions.at(-1)!.agent)}/>{/key}{/if}
 {/if}
 {#if totals?.requests}<h3 class="label">Usage</h3><TotalsView t={totals}/>{/if}
 {#if error}<p class="error">{error}</p>{/if}{#if renameState.error}<p class="error" role="alert">{renameState.error}</p>{/if}
 {:else}<p class="hint label">Select a node</p>{/if}</aside>
<style>
 .question,.recovery{display:grid;gap:8px;padding:10px;margin:10px 0;border:1px solid var(--border);border-radius:var(--radius)}
 .recovery p{margin:0;color:var(--text-2);line-height:1.45}
 .output{white-space:pre-wrap;overflow-wrap:anywhere;max-height:240px;overflow:auto}
 .question p{white-space:pre-wrap;margin:0}.question-actions{display:flex;flex-wrap:wrap;gap:5px}.question-actions input{min-width:0;flex:1}

 aside{width:440px;flex:none;padding:14px;overflow:auto;background:var(--elevated);border:1px solid var(--border-subtle);border-radius:var(--radius);font-size:13px}
 header{display:flex;align-items:center;gap:10px}h2{flex:1;font:600 15px var(--sans);overflow-wrap:anywhere}.dot{width:8px;height:8px;border-radius:50%;flex:none}.rename{height:30px;flex:none;display:inline-flex;align-items:center;justify-content:center;gap:5px;padding:0 9px;border:1px solid color-mix(in srgb,var(--accent) 45%,var(--border));border-radius:var(--radius);background:var(--accent-glow);color:var(--accent);font:600 11px var(--sans);white-space:nowrap;cursor:pointer}.rename:hover:not(:disabled){background:color-mix(in srgb,var(--accent) 18%,var(--surface));border-color:var(--accent)}.rename:disabled{opacity:.55;cursor:default}
 .state{margin:4px 0 0 18px;color:var(--text-2);font-size:12px}dl{display:grid;grid-template-columns:3.5rem 1fr;gap:4px 10px;margin:14px 0;align-items:baseline}dd{overflow-wrap:anywhere;color:var(--text-2);font-size:12px}
 h3{margin:18px 0 6px}.block{white-space:pre-wrap;background:var(--surface);border:1px solid var(--border-subtle);padding:8px 10px;border-radius:var(--radius);font:12px/1.5 var(--mono);color:var(--text-2)}
 .edge{color:var(--text-3);font-size:12px;margin:4px 0}.buttons{display:flex;flex-wrap:wrap;gap:8px;margin-top:14px}.error{color:var(--danger);font-size:12px}.hint{margin-top:8px}
  :global(.copyable) { cursor: copy; position: relative; border-radius: 3px; }
  :global(.copyable:hover) { background: color-mix(in srgb, var(--accent) 10%, transparent); }
  :global(.copyable[data-copied])::after { content: attr(data-copied); position: absolute; right: 4px; top: 0;
    font: 11px var(--mono); color: var(--accent); background: var(--elevated); padding: 0 4px; }
  ul { list-style: none; display: flex; flex-direction: column; gap: 2px; color: var(--text-2); font-size: 12px; }
</style>
