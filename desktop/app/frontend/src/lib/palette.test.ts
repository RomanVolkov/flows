import { expect, test } from 'vitest'
import { actions, mainEntries, liveHarnesses, search } from './palette'
import type { Workspace, LiveSession } from './workspace'

test('matches names by ordered letters and ranks exact names before prefixes', () => {
  const entries = mainEntries(['weekly-review','review','review-all'].map(id => ({
    id, digest:id, version:'1', path:'', origin:'', form:{fields:[]},
  })))
  expect(search(entries,'').slice(0,actions.length)).toEqual(actions)
  expect(search(entries,'REVIEw').map(e=>e.title)).toEqual(['review','review-all','weekly-review'])
  expect(search(entries,'wk rv').map(e=>e.title)).toEqual(['weekly-review'])
  expect(search(entries,'zz')).toEqual([])
})

test('joins each current harness attempt to a running host and includes its workflow', () => {
  const ws: Workspace = {cursor:1, edges:[], nodes:[
    {id:'w',kind:'workflow',name:'Payments',status:'running',run_id:'r'},
    ...['a','b','c','d','e'].map(id=>({id,kind:id==='e'?'tool':'session',name:'Review',status:'running',run_id:'r',parent_id:id==='a'?'w':undefined})),
  ], attempts:['a','b','c','d','e','a'].map((node_id,i)=>({id:String(i),node_id,number:i+1,status:i===3?'succeeded':'running',started_at:i}))}
  const hosts:LiveSession[]=[0,1,3,4,5].map(i=>({session_id:String(i),attempt_id:String(i),status:i===1?'exited':'running',command:'/bin/codex',work_dir:'/',child:{pid:i}}))
  const rows=liveHarnesses(ws,hosts)
  expect(rows).toHaveLength(1)
  expect(search(rows,'pay')).toEqual([expect.objectContaining({id:'a',attempt:'5',detail:'codex · running · Payments'})])
  hosts[1].status='running'
  expect(liveHarnesses(ws,hosts).map(row=>row.title)).toEqual(['Review','Review'])
})
