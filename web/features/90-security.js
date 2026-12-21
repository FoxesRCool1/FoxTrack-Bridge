// Settings, Security and sharing: the optional dashboard password and API tokens.
(function () {
    const S = '#settings-security';
    const style = document.createElement('style');
    style.textContent = `
        ${S} .sec-row { display: flex; align-items: center; justify-content: space-between; gap: .75rem; min-height: 2.75rem; padding: .5rem .75rem; border: 1px solid var(--border); border-radius: 8px; }
        ${S} .sec-row + .sec-row { margin-top: .5rem; }
        ${S} .sec-token { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: .8125rem; word-break: break-all; padding: .625rem .75rem; border-radius: 8px; background: var(--panel-2); }
        ${S} .sec-dot { width: .375rem; height: .375rem; border-radius: 9999px; flex-shrink: 0; }
        ${S} .sec-skel { height: 2.75rem; border-radius: 8px; background: var(--panel-2); }
        ${S} .sec-num { font-variant-numeric: tabular-nums; }
    `;
    document.head.appendChild(style);

    let view = null;
    let shares = null;
    let localOnly = false;

    function fmtDate(sec) {
        try { return new Date(sec * 1000).toLocaleDateString(undefined, { year: 'numeric', month: 'short', day: 'numeric' }); }
        catch (_) { return ''; }
    }

    // "created Mar 3, 2026": one sentence with the date as {0}, so it translates.
    const createdOn = d => fill('created {0}', d);

    function render(el) {
        if (!view) {
            el.innerHTML = '<h2 class="font-heading text-xl font-medium leading-tight">Security and sharing</h2>'
                + '<div class="mt-5 space-y-2" aria-busy="true"><div class="sec-skel"></div><div class="sec-skel"></div></div>';
            return;
        }
        const on = view.password_set;
        const tokens = view.tokens || [];
        const shareList = shares || [];
        const printers = (typeof configuredPrinters !== 'undefined' && Array.isArray(configuredPrinters)) ? configuredPrinters : [];
        el.innerHTML = `
            <h2 class="font-heading text-xl font-medium leading-tight">Security and sharing</h2>
            <p class="mt-1.5 text-sm text-text-2">${on
                ? 'The dashboard and API need the password. Scripts and Home Assistant can use an API token instead.'
                : 'Anyone on your network can open this dashboard and control your printers. Set a password to stop that.'}</p>
            <p class="mt-4 text-xs flex items-center gap-1.5" role="status">
                <span class="sec-dot" style="background:var(${on ? '--accent' : '--warning'})"></span>
                <span class="${on ? 'text-text' : 'text-warning'}">${on ? 'Password on' : 'No password'}</span>
            </p>

            <form id="secPwForm" class="mt-5 space-y-4" novalidate>
                <input type="text" name="username" value="FoxTrack Bridge" autocomplete="username" class="hidden" aria-hidden="true" tabindex="-1">
                ${on ? `<div>
                    <label for="secCurrent" class="field-label">Current password</label>
                    <input id="secCurrent" type="password" class="field" autocomplete="current-password">
                </div>` : ''}
                <div>
                    <label for="secNew" class="field-label flex items-center gap-1">${on ? 'New password' : 'Password'} ${tip('<span id="secNewHelp">At least 8 characters. Everyone else is signed out when it changes.</span>', 'About the new password')}</label>
                    <input id="secNew" type="password" class="field" autocomplete="new-password" minlength="8" aria-describedby="secNewHelp">
                    ${foxtrackLinked() ? '<p class="mt-1.5 text-xs text-text-2">With a password, FoxTrack\'s live camera stops. Pause, resume and stop still work, a few seconds slower.</p>' : ''}
                </div>
                <div class="flex flex-wrap items-center justify-end gap-2">
                    ${on ? '<button type="button" id="secRemove" class="btn-danger btn-lg">Remove password</button>' : ''}
                    <button type="submit" id="secSave" class="btn-primary btn-lg">${on ? 'Change password' : 'Set password'}</button>
                </div>
            </form>
            ${on ? `<div class="mt-3 text-xs text-text-2 flex items-center gap-1">Forgot the password? ${tip('<span data-i18n-html>Stop the Bridge, run it once with <code>--reset-password</code>, then start it again.</span> <a href="https://github.com/FoxesRCool1/FoxTrack-Bridge#forgot-password" target="_blank" rel="noopener">Steps in the README</a>', 'About a forgotten password')}</div>
                <div class="mt-4 flex flex-wrap justify-end gap-2">
                    <button type="button" id="secSignOutAll" class="btn-outline">Sign out everywhere</button>
                    <button type="button" id="secSignOut" class="btn-ghost">Sign out of this browser</button></div>` : ''}

            <div class="mt-8 pt-6 border-t border-border">
                <div class="flex items-center gap-2">
                    <h3 class="text-sm font-medium">API tokens</h3>
                    ${tip('<span data-i18n-html>For Home Assistant, Prometheus or your own scripts. Send it as <code>Authorization: Bearer &lt;token&gt;</code>. A token needs a password first. A read token can look but not change anything, so use it for Prometheus; make a full token only for something that must control printers.</span>', 'About API tokens')}
                </div>
                <div id="secTokenList" class="mt-3">
                    ${tokens.length ? tokens.map(t => `
                        <div class="sec-row">
                            <div class="min-w-0">
                                <p class="text-sm font-medium truncate" data-no-i18n>${escHtml(t.name)}</p>
                                <p class="text-xs text-text-2 sec-num">…${escHtml(t.hint)} · <span>${t.scope === 'read' ? 'Read only' : 'Full access'}</span> · <span>${createdOn(escHtml(fmtDate(t.created_at)))}</span></p>
                            </div>
                            <button type="button" class="btn-danger btn-xs" data-revoke="${escHtml(t.id)}" aria-label="Revoke ${escHtml(t.name)}">Revoke</button>
                        </div>`).join('') : '<p class="text-xs text-text-2">No tokens yet.</p>'}
                </div>
                <div id="secNewToken" class="hidden mt-3"></div>
                ${on ? '' : '<p class="mt-3 text-xs text-text-2" id="secTokenNeedPw">Set a password above to create API tokens.</p>'}
                <form id="secTokenForm" class="mt-4 flex flex-wrap gap-2" novalidate>
                    <label for="secTokenName" class="sr-only">Token name</label>
                    <input id="secTokenName" class="field flex-1 min-w-[10rem]" placeholder="Name, e.g. Prometheus" maxlength="60" ${on ? '' : 'disabled'}>
                    <div class="select-wrap">
                        <label for="secTokenScope" class="sr-only">What the token may do</label>
                        <select id="secTokenScope" class="field" ${on ? '' : 'disabled'}>
                            <option value="read">Read only</option>
                            <option value="full">Full access</option>
                        </select><i class="fas fa-chevron-down"></i>
                    </div>
                    <button type="submit" class="btn-outline btn-lg shrink-0" ${on ? '' : 'disabled'}>Create token</button>
                </form>
            </div>

            <div class="mt-8 pt-6 border-t border-border">
                <div class="flex items-center gap-2">
                    <h3 class="text-sm font-medium">Share links</h3>
                    ${tip('<span data-i18n-html>A read-only page with one printer\'s progress, temperatures and, if you allow it, a camera picture. Anyone with the link who can reach this Bridge can open it. No controls, no other printers.</span>', 'About share links')}
                </div>
                <div id="secShareList" class="mt-3">
                    ${shareList.length ? shareList.map(s => `
                        <div class="sec-row">
                            <div class="min-w-0">
                                <p class="text-sm font-medium truncate" data-no-i18n>${escHtml(s.name)}</p>
                                <p class="text-xs text-text-2 sec-num">${s.printer_name ? '<span data-no-i18n>' + escHtml(s.printer_name) + '</span>' : '<span>Printer removed</span>'} · <span>${s.camera ? 'Camera' : 'No camera'}</span> · <span>${createdOn(escHtml(fmtDate(s.created_at)))}</span> · <span>${s.expires_at ? (s.expired ? 'Expired' : fill('expires {0}', escHtml(fmtDate(s.expires_at)))) : 'Never expires'}</span> · …${escHtml(s.hint)}</p>
                            </div>
                            <button type="button" class="btn-danger btn-xs" data-share-revoke="${escHtml(s.id)}" aria-label="Revoke ${escHtml(s.name)}">Revoke</button>
                        </div>`).join('') : '<p class="text-xs text-text-2">No share links yet.</p>'}
                </div>
                <div id="secNewShare" class="hidden mt-3"></div>
                <form id="secShareForm" class="mt-4" novalidate>
                    <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
                        <div>
                            <label for="secSharePrinter" class="field-label">Printer</label>
                            <div class="select-wrap">
                                <select id="secSharePrinter" class="field" data-no-i18n>
                                    ${printers.length ? printers.map(p => `<option value="${escHtml(p.id)}" data-no-i18n>${escHtml(p.name)}</option>`).join('') : '<option value="" data-no-i18n>No printers</option>'}
                                </select><i class="fas fa-chevron-down"></i>
                            </div>
                        </div>
                        <div>
                            <label for="secShareName" class="field-label">Name</label>
                            <input id="secShareName" class="field" placeholder="e.g. Living room" maxlength="60">
                        </div>
                        <div>
                            <label for="secShareDays" class="field-label">How long the link works</label>
                            <div class="select-wrap">
                                <select id="secShareDays" class="field">
                                    <option value="7">Works for 7 days</option>
                                    <option value="30">Works for 30 days</option>
                                    <option value="90">Works for 90 days</option>
                                    <option value="0">Never expires</option>
                                </select><i class="fas fa-chevron-down"></i>
                            </div>
                        </div>
                        <div class="flex items-end">
                            <label class="inline-flex items-center gap-2 cursor-pointer tap-32 min-h-[2.25rem]"><input type="checkbox" id="secShareCamera" class="w-4 h-4 rounded"> Show the camera</label>
                        </div>
                    </div>
                    <div class="mt-3 flex flex-wrap items-center gap-3">
                        <button type="submit" class="btn-outline btn-lg shrink-0" ${printers.length ? '' : 'disabled'}>Create link</button>
                        ${printers.length ? '' : '<span class="text-xs text-text-2">Add a printer first.</span>'}
                    </div>
                </form>
            </div>

            <div class="mt-8 pt-6 border-t border-border">
                <h3 class="text-sm font-medium">Who can reach the dashboard</h3>
                <label class="mt-3 flex items-start gap-2 cursor-pointer"><input type="checkbox" id="secLocalOnly" class="w-4 h-4 rounded mt-0.5" ${localOnly ? 'checked' : ''}>
                    <span class="text-sm">Only this computer<span class="block text-xs text-text-2">The dashboard stops answering other devices on your network. Takes effect when the Bridge restarts. Leave this off in Docker.</span></span></label>
                <div class="mt-4">
                    <label for="secFrameAllow" class="field-label flex items-center gap-1">Pages that may show this dashboard ${tip('<span data-i18n-html>One address per line, like <code>https://homeassistant.local:8123</code>. Needed for a Home Assistant panel that shows the dashboard in a frame. Every other site is refused.</span>', 'About framing')}</label>
                    <textarea id="secFrameAllow" class="field field-mono" rows="2" placeholder="https://homeassistant.local:8123">${escHtml((view.framing_allow || []).join('\n'))}</textarea>
                    ${view.framing_set ? '' : '<p class="mt-1.5 text-xs text-text-2">This Bridge was set up before this option, so other sites can still frame it until you save here.</p>'}
                    <div class="mt-2 flex justify-end"><button type="button" id="secFrameSave" class="btn-outline">Save</button></div>
                </div>
            </div>`;
        wire(el);
        if (typeof checkPasswordBanner === 'function') checkPasswordBanner();
    }

    function wire(el) {
        el.querySelector('#secPwForm').addEventListener('submit', async e => {
            e.preventDefault();
            const cur = el.querySelector('#secCurrent');
            const nw = el.querySelector('#secNew');
            if ((nw.value || '').length < 8) { nw.classList.add('field-invalid'); nw.focus(); toast('Use at least 8 characters.', 'error'); return; }
            nw.classList.remove('field-invalid');
            const btn = el.querySelector('#secSave');
            btn.disabled = true;
            try {
                view = await apiFetch('/api/security', { method: 'POST', body: JSON.stringify({ current: cur ? cur.value : '', new: nw.value }) });
                toast(view.password_set ? 'Password saved. This browser stays signed in.' : 'Saved.');
                if (view.tokens_revoked) toast(fill('{0} API token(s) made before the password were removed. Create new ones.', view.tokens_revoked), 'info');
                render(el);
            } catch (err) {
                btn.disabled = false;
                toast(friendlyError(err.message), 'error');
                if (cur && /current/i.test(err.message)) { cur.classList.add('field-invalid'); cur.focus(); }
            }
        });
        const rm = el.querySelector('#secRemove');
        if (rm) rm.addEventListener('click', async () => {
            const cur = el.querySelector('#secCurrent');
            if (!cur.value) { cur.classList.add('field-invalid'); cur.focus(); toast('Type the current password to remove it.', 'error'); return; }
            const ok = await confirmDialog({ title: 'Remove the password?', body: 'Anyone on your network will be able to open the dashboard and control your printers again.', confirmLabel: 'Remove password' });
            if (!ok) return;
            try {
                view = await apiFetch('/api/security', { method: 'POST', body: JSON.stringify({ current: cur.value, remove: true }) });
                toast('Password removed.');
                render(el);
            } catch (err) { toast(friendlyError(err.message), 'error'); }
        });
        const soa = el.querySelector('#secSignOutAll');
        if (soa) soa.addEventListener('click', async () => {
            const ok = await confirmDialog({ title: 'Sign out everywhere?', body: 'Every browser and phone signed in to this dashboard is signed out, including ones set to stay signed in. This browser stays signed in. API tokens keep working.', confirmLabel: 'Sign out everywhere' });
            if (!ok) return;
            try { view = await apiFetch('/api/security/signout-all', { method: 'POST' }); toast('Signed out everywhere else.'); }
            catch (err) { toast(err.message, 'error'); }
        });
        const lo = el.querySelector('#secLocalOnly');
        if (lo) lo.addEventListener('change', async () => {
            try { await apiFetch('/api/config', { method: 'POST', body: JSON.stringify({ listen_local_only: lo.checked }) }); localOnly = lo.checked; toast('Saved. It applies when the Bridge restarts.'); }
            catch (err) { lo.checked = !lo.checked; toast(err.message, 'error'); }
        });
        const fs = el.querySelector('#secFrameSave');
        if (fs) fs.addEventListener('click', async () => {
            const allow = el.querySelector('#secFrameAllow').value.split(/[\s,]+/).filter(Boolean);
            try { view = await apiFetch('/api/security/framing', { method: 'POST', body: JSON.stringify({ allow }) }); toast('Saved.'); render(el); }
            catch (err) { toast(err.message, 'error'); }
        });
        const so = el.querySelector('#secSignOut');
        if (so) so.addEventListener('click', async () => {
            try { await apiFetch('/api/auth/logout', { method: 'POST' }); } catch (_) {}
            location.href = '/login';
        });
        el.querySelector('#secTokenForm').addEventListener('submit', async e => {
            e.preventDefault();
            const name = el.querySelector('#secTokenName').value.trim();
            try {
                const res = await apiFetch('/api/security/tokens', { method: 'POST', body: JSON.stringify({ name, scope: el.querySelector('#secTokenScope').value }) });
                view = res.view;
                render(el);
                const box = el.querySelector('#secNewToken');
                box.classList.remove('hidden');
                box.innerHTML = `<p class="text-xs text-text-2 mb-1.5">Copy it now. It is not shown again.</p>
                    <div class="flex items-center gap-2"><div class="sec-token flex-1 min-w-0" id="secTokVal">${escHtml(res.token)}</div>
                    <button type="button" class="btn-outline shrink-0" id="secCopy" aria-label="Copy token"><i class="fas fa-copy"></i> Copy</button></div>`;
                box.querySelector('#secCopy').addEventListener('click', async () => {
                    try { await navigator.clipboard.writeText(res.token); toast('Token copied.'); }
                    catch (_) { getSelection().selectAllChildren(box.querySelector('#secTokVal')); toast('Select and copy it by hand.', 'info'); }
                });
            } catch (err) { toast(friendlyError(err.message), 'error'); }
        });
        el.querySelectorAll('[data-revoke]').forEach(b => b.addEventListener('click', async () => {
            const name = b.closest('.sec-row').querySelector('p').textContent;
            const ok = await confirmDialog({ title: 'Revoke this token?', body: fill('Anything using "{0}" loses access at once, and the token stops working for good.', name), confirmLabel: 'Revoke' });
            if (!ok) return;
            try {
                view = await apiFetch('/api/security/tokens/' + encodeURIComponent(b.dataset.revoke), { method: 'DELETE' });
                toast('Token revoked.');
                render(el);
            } catch (err) { toast(friendlyError(err.message), 'error'); }
        }));
        el.querySelector('#secShareForm').addEventListener('submit', async e => {
            e.preventDefault();
            const sel = el.querySelector('#secSharePrinter');
            const printerId = sel.value;
            if (!printerId) { sel.classList.add('field-invalid'); sel.focus(); toast('Pick a printer to share.', 'error'); return; }
            sel.classList.remove('field-invalid');
            const body = { name: el.querySelector('#secShareName').value.trim(), printer_id: printerId, camera: el.querySelector('#secShareCamera').checked, expires_in_days: parseInt(el.querySelector('#secShareDays').value, 10) };
            try {
                const res = await apiFetch('/api/shares', { method: 'POST', body: JSON.stringify(body) });
                shares = res.shares;
                render(el);
                const base = linkBase();
                const link = base + res.path;
                // Opened as localhost with no network address known, the link only works here.
                const localOnly = isLocalPage() && base === location.origin;
                const box = el.querySelector('#secNewShare');
                box.classList.remove('hidden');
                box.innerHTML = `<p class="text-xs text-text-2 mb-1.5">Copy it now. It is not shown again.</p>
                    <div class="flex items-center gap-2"><input id="secShareVal" class="field field-mono flex-1 min-w-0" type="text" readonly value="${escHtml(link)}">
                    <button type="button" class="btn-outline shrink-0" id="secShareCopy" aria-label="Copy link"><i class="fas fa-copy"></i> Copy</button></div>
                    <p class="mt-1.5 text-xs text-text-2">${localOnly ? 'This link only works on this computer. Open the dashboard by its network address, then create the link again.' : 'The link works on your network, or through your own proxy.'}</p>`;
                box.querySelector('#secShareCopy').addEventListener('click', async () => {
                    try { await navigator.clipboard.writeText(link); toast('Link copied.'); }
                    catch (_) { const v = box.querySelector('#secShareVal'); v.focus(); v.select(); toast('Select and copy it by hand.', 'info'); }
                });
            } catch (err) { toast(friendlyError(err.message), 'error'); }
        });
        el.querySelectorAll('[data-share-revoke]').forEach(b => b.addEventListener('click', async () => {
            const name = b.closest('.sec-row').querySelector('p').textContent;
            const ok = await confirmDialog({ title: 'Revoke this share link?', body: fill('Anyone using "{0}" loses access at once, and the link stops working for good.', name), confirmLabel: 'Revoke' });
            if (!ok) return;
            try {
                shares = await apiFetch('/api/shares/' + encodeURIComponent(b.dataset.shareRevoke), { method: 'DELETE' });
                toast('Share link revoked.');
                render(el);
            } catch (err) { toast(friendlyError(err.message), 'error'); }
        }));
    }

    async function load(el) {
        try { view = await apiFetch('/api/security'); }
        catch (err) { el.innerHTML = '<h2 class="font-heading text-xl font-medium leading-tight">Security and sharing</h2><p class="mt-3 text-sm text-danger">' + escHtml(friendlyError(err.message)) + '</p>'; return; }
        try { shares = await apiFetch('/api/shares'); }
        catch (_) { shares = []; }
        try { localOnly = !!(await apiFetch('/api/config')).listen_local_only; } catch (_) {}
        render(el);
    }

    registerSettingsTab({
        id: 'security', label: 'Security and sharing', group: 'Bridge', order: 10,
        mount(el) { render(el); load(el); },
        onShow(el) {
            // A reload re-renders the section: it must not wipe a token or link that
            // is shown only once, or a password someone is typing.
            const secretShown = ['#secNewToken', '#secNewShare'].some(q => { const b = el.querySelector(q); return b && !b.classList.contains('hidden'); });
            const typed = ['#secCurrent', '#secNew', '#secTokenName', '#secShareName'].some(q => { const f = el.querySelector(q); return f && f.value !== ''; });
            if (secretShown || typed) return;
            load(el);
        },
    });
})();
