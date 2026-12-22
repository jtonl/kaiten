package main

import (
	"encoding/json"
	"net/http"
	"time"
)

// statusPass is a pass as the admin page's refresh script needs it. It never
// carries the pass token or its hash.
type statusPass struct {
	ID       int64    `json:"id"`
	Label    string   `json:"label"`
	Status   string   `json:"status"`
	Created  string   `json:"created"`
	Expires  string   `json:"expires"`
	LastUsed *string  `json:"last_used"`
	Files    []string `json:"files"`
}

type statusJob struct {
	Name    string `json:"name"`
	Quality string `json:"quality"`
	State   string `json:"state"`
	Percent int    `json:"percent"`
	Error   string `json:"error"`
}

type statusPrepared struct {
	Name   string  `json:"name"`
	Height int     `json:"height"`
	SizeMB float64 `json:"size_mb"`
	Key    string  `json:"key"`
}

// statusTitle is a library file's title field: what it holds and what is suggested.
type statusTitle struct {
	Path       string `json:"path"`
	Value      string `json:"value"`
	Suggestion string `json:"suggestion"`
}

type adminStatus struct {
	Passes   []statusPass     `json:"passes"`
	Jobs     []statusJob      `json:"jobs"`
	Prepared []statusPrepared `json:"prepared"`
	Titles   []statusTitle    `json:"titles"`
}

// handleStatus answers the admin page's refresh script with what the passes
// table and the prepared-copies table show.
func (a *Auth) handleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if _, ok := a.adminSessionFor(r); !ok {
		http.Error(w, "Sign in required", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	passes, err := a.ListPasses()
	if err != nil {
		http.Error(w, "Error reading passes", http.StatusInternalServerError)
		return
	}
	now := a.now()
	st := adminStatus{Passes: []statusPass{}, Jobs: []statusJob{}, Prepared: []statusPrepared{}, Titles: []statusTitle{}}
	for _, p := range passes {
		sp := statusPass{
			ID:      p.ID,
			Label:   p.Label,
			Status:  p.Status(now),
			Created: p.CreatedAt.UTC().Format(time.RFC3339),
			Expires: p.ExpiresAt.UTC().Format(time.RFC3339),
			Files:   append([]string{}, p.Files...),
		}
		if p.LastUsedAt != nil {
			s := p.LastUsedAt.UTC().Format(time.RFC3339)
			sp.LastUsed = &s
		}
		st.Passes = append(st.Passes, sp)
	}
	if a.transcoder != nil && a.resolve != nil {
		for _, j := range a.transcoder.Jobs() {
			st.Jobs = append(st.Jobs, statusJob{Name: j.Name, Quality: j.Quality, State: j.State, Percent: j.Percent, Error: j.Error})
		}
		for _, p := range a.transcoder.ListPrepared() {
			st.Prepared = append(st.Prepared, statusPrepared{Name: p.Name, Height: p.Height, SizeMB: p.SizeMB, Key: p.Key})
		}
	}
	if a.library != nil {
		for _, f := range a.library() {
			value, suggestion := a.titleAndSuggestion(f.Name)
			st.Titles = append(st.Titles, statusTitle{Path: f.Name, Value: value, Suggestion: suggestion})
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(st)
}

// refreshScript keeps the passes and prepared-copies tables current. It
// updates rows by key, touching only cells whose content changed, and builds
// every node with DOM methods and textContent.
const refreshScript = `
(function () {
    var passes = document.getElementById('passes');
    var prepared = document.getElementById('prepared');
    var csrf = document.body.getAttribute('data-csrf') || '';
    var timer = null, busy = false, stopped = false;

    function el(tag, cls, text) {
        var n = document.createElement(tag);
        if (cls) { n.className = cls; }
        if (text !== undefined) { n.textContent = text; }
        return n;
    }
    function setText(n, s) { if (n.textContent !== s) { n.textContent = s; } }
    function setClass(n, c) { if (n.className !== c) { n.className = c; } }
    function setAttr(n, k, v) { if (n.getAttribute(k) !== v) { n.setAttribute(k, v); } }
    function two(n) { return n < 10 ? '0' + n : String(n); }
    function stamp(iso) {
        var d = new Date(iso);
        return d.getUTCFullYear() + '-' + two(d.getUTCMonth() + 1) + '-' + two(d.getUTCDate()) + ' ' + two(d.getUTCHours()) + ':' + two(d.getUTCMinutes()) + ' UTC';
    }
    function hidden(n, h) { if (n && n.hidden !== h) { n.hidden = h; } }
    function hiddenField(name, value) {
        var i = el('input');
        i.type = 'hidden'; i.name = name; i.value = value;
        return i;
    }
    function actionForm(action, field, value, label) {
        var f = el('form', 'inline');
        f.method = 'post'; f.action = action;
        f.appendChild(hiddenField('csrf', csrf));
        f.appendChild(hiddenField(field, value));
        var b = el('button', 'danger', label);
        b.type = 'submit';
        f.appendChild(b);
        return f;
    }

    // sync makes the rows of table's body match items, in order, keeping the
    // rows that already exist.
    function sync(table, attr, items, keyOf, make, update) {
        var body = table.tBodies[0];
        var old = {};
        Array.prototype.forEach.call(body.children, function (r) { old[r.getAttribute(attr)] = r; });
        var prev = null;
        items.forEach(function (it) {
            var k = keyOf(it);
            var row = old[k];
            if (row) { delete old[k]; update(row, it); } else { row = make(it); }
            var want = prev ? prev.nextElementSibling : body.firstElementChild;
            if (row !== want) { body.insertBefore(row, want); }
            prev = row;
        });
        Object.keys(old).forEach(function (k) { body.removeChild(old[k]); });
    }

    function currentFiles(cell) {
        var lis = cell.querySelectorAll('li');
        if (lis.length) { return Array.prototype.map.call(lis, function (li) { return li.textContent; }); }
        return [cell.textContent];
    }
    function fillFiles(cell, files) {
        while (cell.firstChild) { cell.removeChild(cell.firstChild); }
        if (files.length === 1) { cell.textContent = files[0]; return; }
        var d = el('details');
        d.appendChild(el('summary', '', files.length + ' files'));
        var ul = el('ul');
        files.forEach(function (f) { ul.appendChild(el('li', '', f)); });
        d.appendChild(ul);
        cell.appendChild(d);
    }
    function fillLabel(cell, label) {
        while (cell.firstChild) { cell.removeChild(cell.firstChild); }
        if (label) { cell.textContent = label; } else { cell.appendChild(el('span', 'muted', '(no label)')); }
    }
    function updatePass(row, p) {
        var c = row.cells;
        var wantLabel = p.label ? p.label : '(no label)';
        if (c[0].textContent !== wantLabel) { fillLabel(c[0], p.label); }
        if (currentFiles(c[1]).join('\n') !== p.files.join('\n')) { fillFiles(c[1], p.files); }
        setClass(c[2], p.status); setText(c[2], p.status);
        setText(c[3], stamp(p.created));
        setText(c[4], stamp(p.expires));
        setText(c[5], p.last_used ? stamp(p.last_used) : 'never');
        var form = c[6].querySelector('form');
        if (p.status === 'active' && !form) { c[6].appendChild(actionForm('/admin/revoke', 'id', String(p.id), 'Revoke')); }
        if (p.status !== 'active' && form) { c[6].removeChild(form); }
    }
    function makePass(p) {
        var row = el('tr');
        row.setAttribute('data-pass-id', String(p.id));
        for (var i = 0; i < 7; i++) { row.appendChild(el('td')); }
        row.cells[5].className = 'last-used';
        fillLabel(row.cells[0], p.label);
        fillFiles(row.cells[1], p.files);
        updatePass(row, p);
        return row;
    }

    function jobClass(state) {
        return state === 'failed' ? 'error' : (state === 'queued' || state === 'running') ? state : 'muted';
    }
    function updateJob(row, j) {
        setAttr(row, 'data-state', j.state);
        var c = row.cells;
        setText(c[0], j.name);
        setText(c[1], j.quality);
        var cell = c[2];
        setClass(cell, jobClass(j.state));
        var st = cell.querySelector('.state');
        if (!st) { st = el('span', 'state'); cell.insertBefore(st, cell.firstChild); }
        setText(st, j.state);
        var pc = cell.querySelector('.percent');
        if (j.state === 'running') {
            if (!pc) { cell.appendChild(document.createTextNode(' ')); pc = el('span', 'percent'); cell.appendChild(pc); }
            setText(pc, j.percent + '%');
        } else if (pc) {
            if (pc.previousSibling && pc.previousSibling.nodeType === 3) { cell.removeChild(pc.previousSibling); }
            cell.removeChild(pc);
        }
        var er = cell.querySelector('.err');
        if (j.error) {
            if (!er) { er = el('span', 'err'); cell.appendChild(er); }
            setText(er, ': ' + j.error);
        } else if (er) { cell.removeChild(er); }
    }
    function makeJob(j) {
        var row = el('tr', 'job');
        row.setAttribute('data-key', 'job:' + j.name + '|' + j.quality);
        for (var i = 0; i < 5; i++) { row.appendChild(el('td')); }
        updateJob(row, j);
        return row;
    }
    function updatePrepared(row, p) {
        var c = row.cells;
        setText(c[0], p.name);
        setText(c[1], p.height + 'p');
        setText(c[3], p.size_mb.toFixed(0) + ' MB');
    }
    function makePrepared(p) {
        var row = el('tr');
        row.setAttribute('data-key', 'prep:' + p.key);
        for (var i = 0; i < 5; i++) { row.appendChild(el('td')); }
        row.cells[2].className = 'ready';
        row.cells[2].textContent = 'ready';
        row.cells[4].appendChild(actionForm('/admin/prepared/delete', 'key', p.key, 'Delete'));
        updatePrepared(row, p);
        return row;
    }

    // applyTitles follows the suggestions as they change: the placeholder and
    // data-suggestion always, the value only while the field still holds the
    // previous suggestion and is not being edited.
    function applyTitles(items) {
        var fields = {};
        Array.prototype.forEach.call(document.querySelectorAll('input.title'), function (i) { fields[i.name] = i; });
        items.forEach(function (t) {
            var f = fields['title:' + t.path];
            if (!f) { return; }
            var prev = f.getAttribute('data-suggestion');
            if (prev === t.suggestion) { return; }
            if (f.value === prev && document.activeElement !== f && f.value !== t.value) { f.value = t.value; }
            setAttr(f, 'data-suggestion', t.suggestion);
            setAttr(f, 'placeholder', t.suggestion);
        });
    }

    function apply(d) {
        if (d.titles) { applyTitles(d.titles); }
        if (passes) {
            sync(passes, 'data-pass-id', d.passes, function (p) { return String(p.id); }, makePass, updatePass);
            hidden(passes, d.passes.length === 0);
            hidden(document.getElementById('no-passes'), d.passes.length !== 0);
        }
        if (prepared) {
            var items = d.jobs.map(function (j) { return { job: j }; }).concat(d.prepared.map(function (p) { return { prep: p }; }));
            sync(prepared, 'data-key', items,
                function (it) { return it.job ? 'job:' + it.job.name + '|' + it.job.quality : 'prep:' + it.prep.key; },
                function (it) { return it.job ? makeJob(it.job) : makePrepared(it.prep); },
                function (row, it) { if (it.job) { updateJob(row, it.job); } else { updatePrepared(row, it.prep); } });
            hidden(prepared, items.length === 0);
            hidden(document.getElementById('prepared-title'), items.length === 0);
        }
    }

    function delay() {
        var busyJobs = document.querySelector('#prepared tr.job[data-state="queued"], #prepared tr.job[data-state="running"]');
        return busyJobs ? 2000 : 15000;
    }
    function schedule() {
        clearTimeout(timer);
        if (stopped || document.hidden) { return; }
        timer = setTimeout(tick, delay());
    }
    function tick() {
        if (stopped || document.hidden || busy) { return; }
        busy = true;
        fetch('/admin/status.json', { credentials: 'same-origin', cache: 'no-store', headers: { 'Accept': 'application/json' } })
            .then(function (r) {
                if (r.status === 401 || r.status === 403 || r.redirected) { stopped = true; return null; }
                var type = r.headers.get('Content-Type') || '';
                if (!r.ok || type.indexOf('application/json') !== 0) { return null; }
                return r.json();
            })
            .then(function (d) { if (d) { apply(d); } })
            .catch(function () {})
            .then(function () { busy = false; schedule(); });
    }
    document.addEventListener('visibilitychange', function () {
        clearTimeout(timer);
        if (!document.hidden && !stopped) { tick(); }
    });
    schedule();
})();
`
