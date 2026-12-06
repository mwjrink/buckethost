package main

import (
	"html/template"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"time"
)

type adminBucket struct {
	Name     string
	Files    int
	Bytes    int64
	Modified time.Time
}

type adminData struct {
	Buckets     []adminBucket
	BucketCount int
	TotalFiles  int
	TotalBytes  int64
	Open        bool
}

func age(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return strconv.Itoa(int(d.Minutes())) + "m ago"
	case d < 24*time.Hour:
		return strconv.Itoa(int(d.Hours())) + "h ago"
	default:
		return strconv.Itoa(int(d.Hours()/24)) + "d ago"
	}
}

var adminTmpl = template.Must(template.New("admin").Funcs(template.FuncMap{
	"bytes": fmtBytes,
	"age":   age,
}).Parse(adminPageHTML))

func (a *app) listBuckets() []adminBucket {
	entries, err := os.ReadDir(a.cfg.dataDir)
	if err != nil {
		return nil
	}
	var out []adminBucket
	for _, e := range entries {
		if !e.IsDir() || !validWord(e.Name()) {
			continue
		}
		files, size, mod := bucketStats(a.bucketDir(e.Name()))
		out = append(out, adminBucket{Name: e.Name(), Files: files, Bytes: size, Modified: mod})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Modified.After(out[j].Modified) })
	return out
}

func (a *app) handleAdminPage(w http.ResponseWriter, r *http.Request) {
	buckets := a.listBuckets()
	data := adminData{Buckets: buckets, BucketCount: len(buckets), Open: a.cfg.adminToken == ""}
	for _, b := range buckets {
		data.TotalFiles += b.Files
		data.TotalBytes += b.Bytes
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := adminTmpl.Execute(w, data); err != nil {
		log.Printf("admin page: %v", err)
	}
}

func (a *app) handleAdminDelete(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		httpError(w, http.StatusBadRequest, "invalid form")
		return
	}
	for _, name := range r.Form["bucket"] {
		if !validWord(name) {
			continue
		}
		if err := os.RemoveAll(a.bucketDir(name)); err != nil {
			log.Printf("delete bucket %s: %v", name, err)
			continue
		}
		log.Printf("deleted bucket %s", name)
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *app) handleAdminCleanup(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		httpError(w, http.StatusBadRequest, "invalid form")
		return
	}
	days, err := strconv.Atoi(r.FormValue("days"))
	if err != nil || days < 1 {
		days = 7
	}
	if days > 3650 {
		days = 3650
	}
	cutoff := time.Now().AddDate(0, 0, -days)
	for _, b := range a.listBuckets() {
		if !b.Modified.Before(cutoff) {
			continue
		}
		if err := os.RemoveAll(a.bucketDir(b.Name)); err != nil {
			log.Printf("cleanup bucket %s: %v", b.Name, err)
			continue
		}
		log.Printf("cleaned up bucket %s (last modified %s)", b.Name, b.Modified.Format(time.RFC3339))
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

const adminPageHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>buckethost</title>
<style>
body{font:14px/1.5 system-ui,sans-serif;max-width:60rem;margin:2rem auto;padding:0 1rem;color:#222}
h1{font-size:1.4rem;margin:0 0 .25rem}
p.sub{margin:0 0 1.5rem;color:#666}
table{border-collapse:collapse;width:100%}
th,td{text-align:left;padding:.45rem .6rem;border-bottom:1px solid #ddd}
th{font-weight:600}
td.num{text-align:right;font-variant-numeric:tabular-nums}
code{background:#f3f3f3;padding:.1rem .3rem;border-radius:3px}
.warn{background:#fff4d6;border:1px solid #e5c46b;padding:.5rem .75rem;border-radius:4px}
.empty{color:#888}
button{padding:.4rem .9rem;cursor:pointer}
footer{margin-top:2rem;color:#777;font-size:.85rem}
</style>
</head>
<body>
<h1>buckethost</h1>
<p class="sub">{{.BucketCount}} buckets · {{.TotalFiles}} files · {{bytes .TotalBytes}}</p>
{{if .Open}}<p class="warn">ADMIN_TOKEN is not set — this page is open to anyone who can reach it.</p>{{end}}
<form method="post" action="/admin/delete" onsubmit="return confirm('Delete the selected buckets? This cannot be undone.')">
<table>
<thead><tr><th><input type="checkbox" id="all" title="select all"></th><th>bucket</th><th>files</th><th>size</th><th>modified</th><th>age</th></tr></thead>
<tbody>
{{range .Buckets}}<tr>
<td><input type="checkbox" name="bucket" value="{{.Name}}"></td>
<td><a href="/{{.Name}}/" target="_blank" rel="noreferrer"><code>{{.Name}}</code></a></td>
<td class="num">{{.Files}}</td>
<td class="num">{{bytes .Bytes}}</td>
<td>{{.Modified.Format "2006-01-02 15:04"}}</td>
<td>{{age .Modified}}</td>
</tr>{{else}}<tr><td colspan="6" class="empty">No buckets yet. Send files to POST /write to create one.</td></tr>{{end}}
</tbody>
</table>
<p><button type="submit">Delete selected</button></p>
</form>
<form method="post" action="/admin/cleanup" onsubmit="return confirm('Delete all buckets matching this age?')">
<p>Delete buckets not modified in <input type="number" name="days" value="7" min="1" max="3650" required style="width:5rem"> days
<button type="submit">Clean up</button></p>
</form>
<footer>POST /write · GET /ls · GET /get — headers: X-Bucket, X-Path</footer>
<script>
document.getElementById('all').addEventListener('change', function (e) {
  document.querySelectorAll('input[name="bucket"]').forEach(function (cb) { cb.checked = e.target.checked; });
});
</script>
</body>
</html>
`
