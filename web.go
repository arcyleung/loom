package loom

import (
	"embed"
	"io/fs"
	"net/http"
)

// webAssets keeps the terminal renderer local to the Loom binary. The browser
// does not need a CDN or a separate frontend server to render ANSI output.
//
//go:embed static/*
var webAssets embed.FS

const loginPage = `<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Loom login</title><style>body{font:14px monospace;background:#111;color:#ddd;margin:2rem}form{display:flex;gap:.4rem;max-width:42rem}input,button{font:inherit;background:#222;color:#eee;border:1px solid #555;padding:.35rem}input{flex:1}</style></head>
<body><h1>Loom Head</h1><form method="post" action="/login"><input name="token" type="password" autocomplete="current-password" placeholder="startup token" autofocus><button>login</button></form></body></html>`

const indexPage = `<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Loom</title><link rel="stylesheet" href="/static/xterm.css"><style>
:root{color-scheme:dark}*{box-sizing:border-box}body{margin:0;background:#101214;color:#d8dee9;font:12px/1.3 ui-monospace,SFMono-Regular,Consolas,monospace;height:100vh;overflow:hidden}header{height:28px;border-bottom:1px solid #30343b;padding:5px 8px;display:flex;justify-content:space-between}main{display:grid;grid-template-columns:320px 1fr;height:calc(100vh - 28px)}aside{overflow:auto;border-right:1px solid #30343b;padding:4px}.site,.socket,.session,.pane{padding:2px 4px;cursor:pointer;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}.site{font-weight:700}.socket{padding-left:14px}.session{padding-left:24px}.pane{padding-left:38px;color:#aab2bf}.site:hover,.socket:hover,.session:hover,.pane:hover{background:#252a32}.state{float:right;color:#8bd5a8}.state.error{color:#f38ba8}.error{color:#f38ba8;white-space:normal}section{display:flex;flex-direction:column;min-width:0;min-height:0}#status{padding:4px 8px;border-bottom:1px solid #30343b;height:27px;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}#terminal{flex:1;min-height:0;padding:8px;background:#080a0c;outline:none}#terminal .xterm{height:100%}#inputbar{display:flex;border-top:1px solid #30343b}#input{flex:1;background:#15181c;color:#eee;border:0;padding:6px;font:inherit}button{background:#252a32;color:#eee;border:1px solid #444;padding:4px 7px;font:inherit;cursor:pointer}#spawn{border-top:1px solid #30343b;padding:4px;display:flex;gap:3px}#spawn input{min-width:0;background:#15181c;color:#eee;border:1px solid #444;padding:3px;font:inherit}#spawn input:first-child{width:110px}#spawn input:nth-child(2){flex:1}
</style></head><body><header><span>Loom Head</span><button id="logout">logout</button></header><main><aside><div id="tree">loading…</div><form id="spawn"><input id="agent" placeholder="agent id"><input id="command" value="claude"><button>spawn</button></form></aside><section><div id="status">select a session</div><div id="terminal" tabindex="0" aria-label="remote terminal"></div><form id="inputbar"><input id="input" autocomplete="off" placeholder="send input to selected session"><button>send</button></form></section></main><script src="/static/xterm.js"></script><script src="/static/addon-fit.js"></script><script>
let selected=null,ws=null;const tree=document.querySelector('#tree'),terminalHost=document.querySelector('#terminal'),status=document.querySelector('#status');
const terminal=new Terminal({cursorBlink:true,convertEol:false,scrollback:5000,theme:{background:'#080a0c',foreground:'#d8dee9',cursor:'#d8dee9',selectionBackground:'#334155'}});const fit=new FitAddon.FitAddon();terminal.loadAddon(fit);terminal.open(terminalHost);
function esc(s){return String(s??'').replace(/[&<>]/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;'}[c]))}
function sendResize(){if(ws?.readyState===WebSocket.OPEN){fit.fit();ws.send(JSON.stringify({type:'resize',rows:terminal.rows,cols:terminal.cols}))}}
new ResizeObserver(sendResize).observe(terminalHost);terminal.onData(data=>{if(ws?.readyState===WebSocket.OPEN)ws.send(JSON.stringify({type:'input',data}))});
async function refresh(){const r=await fetch('/api/v1/sites');if(!r.ok){status.textContent='request failed '+r.status;return}const d=await r.json();tree.innerHTML='';for(const site of d.sites){const se=document.createElement('div');se.className='site';se.innerHTML=esc(site.name)+' <span class="state '+(site.status==='error'?'error':'')+'">'+esc(site.status)+'</span>';if(site.error){const e=document.createElement('div');e.className='error';e.textContent=site.error;se.append(e)}tree.append(se);for(const socket of site.sockets){const so=document.createElement('div');so.className='socket';so.textContent='↳ '+socket.label+' ['+socket.status+']';tree.append(so);for(const session of socket.sessions){const ss=document.createElement('div');ss.className='session';ss.textContent='▸ '+session.name+(session.agent?' <'+session.agent+'>':'');ss.onclick=()=>attach(site,socket,session,session.pane_id);tree.append(ss);for(const win of session.windows){for(const pane of win.panes){const pp=document.createElement('div');pp.className='pane';pp.textContent=pane.id+' '+pane.current_command+' <'+pane.agent+'>';pp.onclick=()=>attach(site,socket,session,pane.id);tree.append(pp)}}}}}}
function attach(site,socket,session,paneID){if(ws){ws._loomClosing=true;ws.close()}selected={site,socket,session};terminal.reset();terminal.focus();status.textContent=site.name+' / '+session.name+' connecting…';const proto=location.protocol==='https:'?'wss':'ws';let url=proto+'://'+location.host+'/api/v1/terminal?site_id='+encodeURIComponent(site.id)+'&socket_id='+encodeURIComponent(socket.id)+'&session_id='+encodeURIComponent(session.id);if(paneID)url+='&pane_id='+encodeURIComponent(paneID);const connection=new WebSocket(url);ws=connection;connection.binaryType='arraybuffer';connection.onopen=()=>{status.textContent=site.name+' / '+session.name+' connected';fit.fit();sendResize();terminal.focus()};connection.onmessage=e=>{if(typeof e.data==='string'){try{const m=JSON.parse(e.data);if(m.type==='pong'||m.type==='state')return;if(m.type==='error'){status.textContent=m.code||'terminal error';return}}catch{}}terminal.write(typeof e.data==='string'?e.data:new Uint8Array(e.data))};connection.onclose=e=>{if(ws===connection&&!connection._loomClosing)status.textContent=site.name+' / '+session.name+' closed (code '+e.code+')'};connection.onerror=()=>{if(ws===connection)status.textContent='terminal connection error'};}
document.querySelector('#inputbar').onsubmit=e=>{e.preventDefault();if(ws?.readyState===WebSocket.OPEN){ws.send(JSON.stringify({type:'input',data:document.querySelector('#input').value+'\n'}));document.querySelector('#input').value='';terminal.focus()}};document.querySelector('#logout').onclick=()=>fetch('/logout',{method:'POST'}).then(()=>location='/login');document.querySelector('#spawn').onsubmit=async e=>{e.preventDefault();const agent=document.querySelector('#agent').value.trim();const command=document.querySelector('#command').value.trim();if(!selected){status.textContent='select a site before spawning';return}const r=await fetch('/api/v1/sites/'+encodeURIComponent(selected.site.id)+'/agents',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify({agent_id:agent,command:command.split(/\s+/)})});status.textContent=r.ok?'spawn requested':(await r.text());setTimeout(refresh,500)};refresh();setInterval(refresh,10000);
</script></body></html>`

func staticHandler() http.Handler {
	assets, err := fs.Sub(webAssets, "static")
	if err != nil {
		panic(err)
	}
	return http.StripPrefix("/static/", http.FileServer(http.FS(assets)))
}
