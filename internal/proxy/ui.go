package proxy

import (
	"encoding/json"
	"github.com/mariobgsp/routre/internal/config"
	"html/template"
	"net"
	"net/http"
	"strings"
)

const uiHTML = `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>routre — Local Settings</title><style>
body{font:16px system-ui,sans-serif;max-width:900px;margin:2rem auto;padding:0 1rem;background:#12101f;color:#f0e6d2}
code,textarea,input{font-family:ui-monospace,monospace}textarea{width:100%;height:20rem;background:#0c0a18;color:#f0e6d2;border:1px solid #4a3f5c;padding:.5rem}input{width:100%;padding:.4rem;margin:.2rem 0;background:#0c0a18;color:#f0e6d2;border:1px solid #4a3f5c}
button{margin:.5rem 0;padding:.5rem 1rem;background:#ca8a04;color:#12101f;border:0;cursor:pointer}
</style></head><body>
<h1>routre — Local Settings</h1>
<p>Listening on <code>{{.Listen}}</code> · config <code>{{.ConfigPath}}</code> · keys <code>{{.EnvPath}}</code></p>
<p><label>Key name <input id="envKey" placeholder="OPENCODE_GO_API_KEY"></label> <label>Key value <input id="envVal" type="password" placeholder="sk-..."></label>
<button onclick="setKey()">Save key</button><span id="keyMsg" class="mut"></span></p>
<p><button onclick="saveCfg()">Save config</button><span id="cfgMsg" class="mut"></span></p>
<textarea id="cfg" spellcheck="false">{{.ConfigJSON}}</textarea>
<script>
const msg=(id,t)=>{document.getElementById(id).textContent=t};
async function send(url,body,id){const r=await fetch(url,{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(body)});const j=await r.json().catch(()=>({error:r.statusText}));msg(id,r.ok?' saved ✓':' '+(j.error||r.statusText))}
function saveCfg(){let b;try{b=JSON.parse(document.getElementById('cfg').value)}catch(e){return msg('cfgMsg',' invalid JSON')}send('/ui/api/save',b,'cfgMsg')}
function setKey(){const k=document.getElementById('envKey').value.trim();if(!k)return msg('keyMsg',' key required');send('/ui/api/env',{key:k,value:document.getElementById('envVal').value},'keyMsg')}
</script></body></html>`

var uiTmpl = template.Must(template.New("ui").Parse(uiHTML))

func isLoopbackHost(r *http.Request) bool {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}
func uiAllowed(w http.ResponseWriter, r *http.Request) bool {
	if !isLoopbackHost(r) {
		http.Error(w, "forbidden: Host must be loopback", http.StatusForbidden)
		return false
	}
	if o := r.Header.Get("Origin"); o != "" &&
		!strings.Contains(o, "127.0.0.1") && !strings.Contains(o, "localhost") && !strings.Contains(o, "[::1]") {
		http.Error(w, "forbidden: Origin must be loopback", http.StatusForbidden)
		return false
	}
	return true
}
func (h *Handlers) UIDashboard(w http.ResponseWriter, r *http.Request) {
	if !uiAllowed(w, r) {
		return
	}
	cfg := h.Cfg.Get()
	listen := h.Listen
	if listen == "" {
		listen = cfg.Listen
	}
	j, _ := json.MarshalIndent(cfg, "", "  ")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if uiTmpl.Execute(w, map[string]any{"Listen": listen, "ConfigPath": h.Cfg.Path(), "EnvPath": config.EnvFilePath(h.Cfg.Path()), "ConfigJSON": string(j)}) != nil {
		http.Error(w, "template error", http.StatusInternalServerError)
	}
}
func (h *Handlers) UIConfig(w http.ResponseWriter, r *http.Request) {
	if !uiAllowed(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, h.Cfg.Get())
}
func (h *Handlers) UISave(w http.ResponseWriter, r *http.Request) {
	if !uiAllowed(w, r) {
		return
	}
	body, err := readBody(r.Body, 1<<20)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	var cfg config.Config
	if err := json.Unmarshal(body, &cfg); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON: " + err.Error()})
		return
	}
	if err := h.Cfg.Save(cfg); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
func (h *Handlers) UISetEnv(w http.ResponseWriter, r *http.Request) {
	if !uiAllowed(w, r) {
		return
	}
	body, err := readBody(r.Body, 64<<10)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	var req map[string]string
	if json.Unmarshal(body, &req) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON"})
		return
	}
	key := strings.TrimSpace(req["key"])
	if key == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "key is required"})
		return
	}
	if err := config.SetEnvFileValue(config.EnvFilePath(h.Cfg.Path()), key, req["value"]); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	h.Keys.Set(key, req["value"])
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
