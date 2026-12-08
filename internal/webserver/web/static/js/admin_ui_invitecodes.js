// One-time invitation code management for File Requests (UID 570 feature).
// Loaded as part of the admin bundle (js/admin_*.js concatenated/minified).

let inviteCodesCurrentRequestId = "";

async function inviteCodesApi(path, options) {
    options = options || {};
    const token = await getToken('PERM_MANAGE_FILE_REQUESTS', false);
    const headers = Object.assign({ 'apikey': token }, options.headers || {});
    const response = await fetch('./api/uploadrequest/codes/' + path, Object.assign({}, options, { headers: headers }));
    let data = {};
    try {
        data = await response.json();
    } catch (e) {
        /* non-JSON error response */
    }
    if (!response.ok) {
        const err = new Error(data.ErrorMessage || ('Request failed with status ' + response.status));
        err.status = response.status;
        err.data = data;
        throw err;
    }
    return data;
}

function manageInviteCodes(requestId) {
    inviteCodesCurrentRequestId = requestId;
    const countInput = document.getElementById('inviteCodeCount');
    if (countInput) {
        countInput.value = 2;
    }
    const status = document.getElementById('inviteCodesStatus');
    if (status) {
        status.textContent = '';
    }
    const modalEl = document.getElementById('inviteCodesModal');
    if (!modalEl) {
        alert('Invitation code modal is missing from the page.');
        return;
    }
    const modal = bootstrap.Modal.getOrCreateInstance(modalEl);
    modal.show();
    loadInviteCodes();
}

async function loadInviteCodes() {
    const body = document.getElementById('inviteCodesTableBody');
    const status = document.getElementById('inviteCodesStatus');
    if (body) {
        body.innerHTML = '<tr><td colspan="4" class="text-muted">Loading…</td></tr>';
    }
    try {
        const data = await inviteCodesApi('list', {
            method: 'POST',
            headers: { id: inviteCodesCurrentRequestId }
        });
        renderInviteCodes(data.Codes || []);
        if (status) {
            const unused = (data.Codes || []).filter(c => c.state === 0).length;
            status.textContent = `${data.Codes.length} code(s) total, ${unused} unused.`;
        }
    } catch (e) {
        if (body) {
            body.innerHTML = '';
        }
        if (status) {
            status.textContent = 'Unable to load codes: ' + e.message;
        }
    }
}

function inviteCodeStateBadge(stateText, state) {
    const classes = {
        unused: 'bg-success',
        reserved: 'bg-warning text-dark',
        used: 'bg-secondary',
        revoked: 'bg-danger'
    };
    const badge = document.createElement('span');
    badge.className = 'badge ' + (classes[stateText] || 'bg-secondary');
    badge.textContent = stateText || String(state);
    return badge;
}

function formatInviteCodeTimestamp(unix) {
    if (!unix) {
        return '—';
    }
    return new Date(unix * 1000).toLocaleString();
}

function renderInviteCodes(codes) {
    const body = document.getElementById('inviteCodesTableBody');
    if (!body) {
        return;
    }
    body.innerHTML = '';
    if (codes.length === 0) {
        const tr = document.createElement('tr');
        const td = document.createElement('td');
        td.colSpan = 4;
        td.className = 'text-muted';
        td.textContent = 'No codes yet. Generate one or more codes above.';
        tr.appendChild(td);
        body.appendChild(tr);
        return;
    }
    for (const code of codes) {
        const tr = document.createElement('tr');

        const tdCode = document.createElement('td');
        const codeSpan = document.createElement('code');
        codeSpan.textContent = code.code;
        codeSpan.style.userSelect = 'all';
        codeSpan.style.fontSize = '0.95em';
        const copyBtn = document.createElement('button');
        copyBtn.type = 'button';
        copyBtn.className = 'btn btn-sm btn-outline-light ms-2';
        copyBtn.title = 'Copy code';
        copyBtn.innerHTML = '<i class="bi bi-copy"></i>';
        copyBtn.onclick = () => {
            if (navigator.clipboard && navigator.clipboard.writeText) {
                navigator.clipboard.writeText(code.code).then(() => showToast(1000));
            } else {
                showToast(1000);
            }
        };
        tdCode.appendChild(codeSpan);
        tdCode.appendChild(copyBtn);

        const tdState = document.createElement('td');
        tdState.appendChild(inviteCodeStateBadge(code.statetext, code.state));

        const tdCreated = document.createElement('td');
        tdCreated.className = 'small text-nowrap';
        tdCreated.textContent = formatInviteCodeTimestamp(code.createdat);

        const tdAction = document.createElement('td');
        tdAction.className = 'text-end';
        if (code.state === 0) {
            const revokeBtn = document.createElement('button');
            revokeBtn.type = 'button';
            revokeBtn.className = 'btn btn-sm btn-outline-danger';
            revokeBtn.textContent = 'Revoke';
            revokeBtn.onclick = () => revokeInviteCode(code.id);
            tdAction.appendChild(revokeBtn);
        } else if (code.state === 1) {
            const inUse = document.createElement('span');
            inUse.className = 'small text-warning';
            inUse.textContent = 'Upload in progress';
            tdAction.appendChild(inUse);
        }

        tr.appendChild(tdCode);
        tr.appendChild(tdState);
        tr.appendChild(tdCreated);
        tr.appendChild(tdAction);
        body.appendChild(tr);
    }
}

async function generateInviteCodes() {
    const countInput = document.getElementById('inviteCodeCount');
    const status = document.getElementById('inviteCodesStatus');
    const btn = document.getElementById('inviteCodeGenerateBtn');
    let count = parseInt(countInput ? countInput.value : '1', 10);
    if (isNaN(count) || count < 1) {
        count = 1;
    }
    if (count > 100) {
        count = 100;
    }
    if (btn) {
        btn.disabled = true;
    }
    if (status) {
        status.textContent = 'Generating codes…';
    }
    try {
        const data = await inviteCodesApi('create', {
            method: 'POST',
            headers: { id: inviteCodesCurrentRequestId, count: String(count) }
        });
        const created = data.Codes || [];
        if (status) {
            status.textContent = `Created ${created.length} code(s). Copy and distribute them; the list below shows their state.`;
        }
        await loadInviteCodes();
    } catch (e) {
        if (status) {
            status.textContent = 'Generation failed: ' + e.message;
        }
    } finally {
        if (btn) {
            btn.disabled = false;
        }
    }
}

async function revokeInviteCode(codeId) {
    if (!window.confirm('Revoke this unused invitation code? It will no longer be accepted.')) {
        return;
    }
    try {
        await inviteCodesApi('revoke', {
            method: 'POST',
            headers: { id: inviteCodesCurrentRequestId, codeid: codeId }
        });
        await loadInviteCodes();
    } catch (e) {
        alert('Unable to revoke code: ' + e.message);
    }
}

document.addEventListener('DOMContentLoaded', () => {
    const btn = document.getElementById('inviteCodeGenerateBtn');
    if (btn) {
        btn.addEventListener('click', generateInviteCodes);
    }
});
