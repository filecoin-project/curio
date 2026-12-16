import {css, html, LitElement} from 'https://cdn.jsdelivr.net/gh/lit/dist@3/all/lit-all.min.js';
import RPCCall from '/lib/jsonrpc.mjs';
import '/lib/clipboard-copy.mjs';
import '/lib/cu-wallet-display.mjs';

customElements.define('pdp-msp-allowlist', class PDPMSPAllowlist extends LitElement {
    static properties = {
        audience: { type: String },
        msps: { type: Array },
        loading: { type: Boolean },
        // True once the list has been read. Until then audience and msps are placeholders, not facts.
        loaded: { type: Boolean },
        error: { type: String },
        // Open dialog: { kind: 'add-msp' | 'permissions' | 'add-key', msp, ...fields }.
        dialog: { type: Object },
        dialogError: { type: String },
        busy: { type: Boolean },
    };

    static styles = css`
        :host { display: block; }
        .modal-backdrop {
          position: fixed; inset: 0; background: rgba(0,0,0,0.6);
          display: flex; align-items: center; justify-content: center; z-index: 1050;
        }
        .modal-card {
          background: #1f1f1f; color: #fff; border-radius: .5rem; width: 40rem; max-width: 95vw;
          box-shadow: 0 1rem 3rem rgba(0,0,0,.3);
        }
        .modal-header, .modal-footer { padding: 1rem 1.25rem; border-color: rgba(255,255,255,.1); }
        .modal-header { border-bottom: 1px solid; }
        .modal-footer { border-top: 1px solid; }
        .modal-body { padding: 1rem 1.25rem; }
        .close-btn { background: transparent; border: 0; color: #aaa; font-size: 1.5rem; line-height: 1; }
        .badge { font-size: .85rem; }
        .key-row { display: flex; align-items: center; gap: .5rem; margin-bottom: .35rem; }
        textarea.form-control { font-family: monospace; min-height: 9rem; }
    `;

    constructor() {
        super();
        this.audience = '';
        this.msps = [];
        this.loading = true;
        this.loaded = false;
        this.error = '';
        this.dialog = null;
        this.dialogError = '';
        this.busy = false;
        // A drag that starts inside a dialog and ends on the backdrop also clicks the backdrop.
        this.backdropPressed = false;
        this.load();
    }

    async load() {
        try {
            const res = await RPCCall('PDPMSPList', []);
            this.audience = res?.audience || '';
            this.msps = Array.isArray(res?.msps) ? res.msps : [];
            this.loaded = true;
            this.error = '';
        } catch (e) {
            this.error = e?.message || 'Could not load the MSP list.';
        } finally {
            this.loading = false;
        }
    }

    open(dialog) {
        this.dialog = dialog;
        this.dialogError = '';
    }

    close() {
        this.dialog = null;
        this.dialogError = '';
    }

    // call runs one change, then reloads the list. A failure stays in the open dialog, or on the page when none is open.
    async call(method, params) {
        this.busy = true;
        try {
            await RPCCall(method, params);
            this.close();
            await this.load();
        } catch (e) {
            const message = e?.message || 'The change could not be saved.';
            if (this.dialog) {
                this.dialogError = message;
            } else {
                this.error = message;
            }
        } finally {
            this.busy = false;
        }
    }

    submitAddMSP(e) {
        e.preventDefault();
        const d = this.dialog;
        this.call('PDPMSPAdd', [d.issuer, d.witnessRead, d.restrictedPieces]);
    }

    submitPermissions(e) {
        e.preventDefault();
        const d = this.dialog;
        this.call('PDPMSPSetPermissions', [d.msp.id, d.witnessRead, d.restrictedPieces]);
    }

    submitAddKey(e) {
        e.preventDefault();
        const d = this.dialog;
        // Only the public fields listed below are sent, so nothing else that was pasted leaves the browser.
        const publicFields = ['kty', 'crv', 'kid', 'alg', 'x'];
        let parsed;
        try {
            parsed = JSON.parse(d.jwk);
        } catch (_) {
            this.dialogError = 'This is not valid JSON. Paste the public key as a JSON Web Key.';
            return;
        }
        if (parsed === null || typeof parsed !== 'object' || Array.isArray(parsed)) {
            this.dialogError = 'Paste a single JSON Web Key object.';
            return;
        }
        if (Object.keys(parsed).some((name) => name.toLowerCase() === 'd')) {
            this.dialogError = 'This key contains a private key and was not sent. Paste the public key only.';
            return;
        }
        // A null alg means the same as leaving it out.
        if (parsed.alg === null) {
            delete parsed.alg;
        }
        if (parsed.kty !== 'OKP' || publicFields.some((name) => name in parsed && typeof parsed[name] !== 'string')) {
            this.dialogError = 'Paste a single Ed25519 public key (kty "OKP"). A key set is not accepted.';
            return;
        }
        const jwk = {};
        for (const name of publicFields) {
            if (name in parsed) {
                jwk[name] = parsed[name];
            }
        }
        this.call('PDPMSPAddKey', [d.msp.id, JSON.stringify(jwk)]);
    }

    setEnabled(msp, enabled) {
        if (!enabled && !confirm(`Disable ${msp.issuer}? Its credentials will be refused until you enable it again.`)) {
            return;
        }
        this.call('PDPMSPSetEnabled', [msp.id, enabled]);
    }

    revokeKey(msp, key) {
        if (!confirm(`Revoke key "${key.kid}" of ${msp.issuer}? This cannot be undone. The key and its key ID cannot be registered for this MSP again.`)) {
            return;
        }
        this.call('PDPMSPRevokeKey', [key.id]);
    }

    render() {
        return html`
            <link rel="stylesheet" href="/ux/vendor/bootstrap.min.css">
            <link rel="stylesheet" href="/ux/main.css">
            <div class="container-fluid" style="min-width: 60em;">
                <h2>Trusted MSPs</h2>
                <p class="text-muted">
                    A managed service provider (MSP) on this list can sign short-lived credentials for the operations you allow.
                </p>
                ${this.error ? html`<div class="alert alert-danger">${this.error}</div>` : ''}
                ${this.loading ? html`<div class="text-muted">Loading…</div>` : ''}
                ${this.loaded ? html`
                    ${this.renderAudience()}
                    <button class="btn btn-primary mb-2" ?disabled=${this.busy}
                            @click=${() => this.open({ kind: 'add-msp', issuer: '', witnessRead: true, restrictedPieces: false })}>
                        Add MSP
                    </button>
                    ${this.renderTable()}` : ''}
            </div>
            ${this.renderDialog()}
        `;
    }

    renderAudience() {
        if (!this.audience) {
            return html`
                <div class="alert alert-warning">
                    This node has no public domain name, so it cannot check MSP credentials.
                    Set <code>HTTP.DomainName</code> in the configuration first.
                </div>`;
        }
        return html`
            <div class="alert alert-secondary">
                Audience for this provider: <code>${this.audience}</code>
                <clipboard-copy .text=${this.audience}></clipboard-copy><br>
                Each MSP must set this value as the audience of the credentials it issues to you.
                It comes from this node's HTTP configuration.
            </div>`;
    }

    renderTable() {
        if (this.msps.length === 0) {
            return html`<div class="text-muted">No MSPs registered.</div>`;
        }
        return html`
            <table class="table table-dark table-striped table-bordered mb-0">
                <thead>
                    <tr>
                        <th>Issuer</th>
                        <th>Status</th>
                        <th>Permissions</th>
                        <th>Keys</th>
                        <th>Actions</th>
                    </tr>
                </thead>
                <tbody>
                    ${this.msps.map((msp) => html`
                        <tr>
                            <td><code>${msp.issuer}</code></td>
                            <td>
                                ${msp.enabled
                                    ? html`<span class="badge bg-success">Enabled</span>`
                                    : html`<span class="badge bg-secondary">Disabled</span>`}
                            </td>
                            <td>${this.renderPermissions(msp)}</td>
                            <td>${this.renderKeys(msp)}</td>
                            <td>
                                <div class="d-flex flex-wrap gap-2">
                                    <button class="btn btn-secondary btn-sm" ?disabled=${this.busy}
                                            @click=${() => this.open({
                                                kind: 'permissions', msp,
                                                witnessRead: msp.witness_read,
                                                restrictedPieces: msp.witness_read && msp.witness_restricted_pieces,
                                            })}>
                                        Permissions
                                    </button>
                                    <button class="btn btn-secondary btn-sm" ?disabled=${this.busy}
                                            @click=${() => this.open({ kind: 'add-key', msp, jwk: '' })}>
                                        Add key
                                    </button>
                                    ${msp.enabled
                                        ? html`<button class="btn btn-warning btn-sm" ?disabled=${this.busy} @click=${() => this.setEnabled(msp, false)}>Disable</button>`
                                        : html`<button class="btn btn-success btn-sm" ?disabled=${this.busy} @click=${() => this.setEnabled(msp, true)}>Enable</button>`}
                                </div>
                            </td>
                        </tr>
                    `)}
                </tbody>
            </table>
        `;
    }

    renderPermissions(msp) {
        // Restricted pieces only applies together with inclusion proofs, so on its own it grants nothing.
        if (!msp.witness_read) {
            return html`<span class="text-muted">None</span>`;
        }
        return html`
            <div class="d-flex flex-wrap gap-1">
                <span class="badge text-bg-info">Inclusion proofs</span>
                ${msp.witness_restricted_pieces
                    ? html`<span class="badge text-bg-info">Restricted pieces</span>`
                    : ''}
            </div>
        `;
    }

    renderKeys(msp) {
        if (msp.keys.length === 0) {
            return html`<span class="text-muted">No keys. Credentials from this MSP are refused until you add one.</span>`;
        }
        return msp.keys.map((key) => html`
            <div class="key-row">
                <code class="text-nowrap"><cu-wallet-display .wallet_id=${key.kid}></cu-wallet-display></code>
                <span class="text-muted">${key.alg}</span>
                ${key.revoked_at
                    ? html`<span class="badge bg-secondary">Revoked</span>`
                    : html`
                        <span class="badge bg-success">Active</span>
                        <button class="btn btn-danger btn-sm" ?disabled=${this.busy} @click=${() => this.revokeKey(msp, key)}>Revoke</button>`}
            </div>
        `);
    }

    renderDialog() {
        const d = this.dialog;
        if (!d) {
            return '';
        }
        const dialogs = {
            'add-msp': { title: 'Add MSP', submit: this.submitAddMSP, action: 'Add', body: () => html`
                <div class="mb-3">
                    <label class="form-label">Issuer</label>
                    <input class="form-control" type="text" required placeholder="https://msp.example.com"
                           .value=${d.issuer} @input=${(e) => { d.issuer = e.target.value; }}>
                    <div class="form-text text-muted">The issuer value this MSP puts in its credentials. Ask the MSP for it.</div>
                </div>
                ${this.renderPermissionInputs(d)}` },
            'permissions': { title: `Permissions for ${d.msp?.issuer}`, submit: this.submitPermissions, action: 'Save', body: () =>
                this.renderPermissionInputs(d) },
            'add-key': { title: `Add key for ${d.msp?.issuer}`, submit: this.submitAddKey, action: 'Add key', body: () => html`
                <div class="mb-3">
                    <label class="form-label">Public key (JSON Web Key)</label>
                    <textarea class="form-control" required spellcheck="false"
                              placeholder='{"kty":"OKP","crv":"Ed25519","kid":"key-1","x":"…"}'
                              .value=${d.jwk} @input=${(e) => { d.jwk = e.target.value; }}></textarea>
                    <div class="form-text text-muted">
                        An Ed25519 public key with a key ID. Never paste a private key.
                        Several keys can be active at once, so add the new key before you revoke the old one.
                    </div>
                </div>` },
        };
        const view = dialogs[d.kind];
        return html`
            <div class="modal-backdrop"
                 @mousedown=${(e) => { this.backdropPressed = e.target === e.currentTarget; }}
                 @click=${(e) => { if (this.backdropPressed && e.target === e.currentTarget) this.close(); }}>
                <form class="modal-card" @submit=${view.submit}>
                    <div class="modal-header justify-content-between">
                        <h5 class="mb-0">${view.title}</h5>
                        <button type="button" class="close-btn" @click=${this.close} aria-label="Close">&times;</button>
                    </div>
                    <div class="modal-body">
                        ${this.dialogError ? html`<div class="alert alert-danger">${this.dialogError}</div>` : ''}
                        ${view.body()}
                    </div>
                    <div class="modal-footer gap-2">
                        <button type="button" class="btn btn-secondary" @click=${this.close}>Cancel</button>
                        <button type="submit" class="btn btn-primary" ?disabled=${this.busy}>${view.action}</button>
                    </div>
                </form>
            </div>
        `;
    }

    renderPermissionInputs(d) {
        return html`
            <div class="mb-2 form-check">
                <input class="form-check-input" type="checkbox" id="msp-witness-read"
                       .checked=${d.witnessRead}
                       @change=${(e) => { this.dialog = { ...d, witnessRead: e.target.checked, restrictedPieces: false }; }}>
                <label class="form-check-label" for="msp-witness-read">Request piece inclusion proofs</label>
            </div>
            <div class="mb-2 ms-4 form-check">
                <input class="form-check-input" type="checkbox" id="msp-restricted-pieces"
                       .checked=${d.restrictedPieces} ?disabled=${!d.witnessRead}
                       @change=${(e) => { this.dialog = { ...d, restrictedPieces: e.target.checked }; }}>
                <label class="form-check-label" for="msp-restricted-pieces">Include restricted pieces</label>
                <div class="form-text text-muted">
                    Lets this MSP get inclusion proofs for every restricted piece stored here, without a grant from the data owner.
                </div>
            </div>
        `;
    }
});
