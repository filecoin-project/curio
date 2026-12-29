import {css, html, LitElement} from 'https://cdn.jsdelivr.net/gh/lit/dist@3/all/lit-all.min.js';
import RPCCall from '/lib/jsonrpc.mjs';
import '/lib/clipboard-copy.mjs';
import '/lib/cu-wallet-display.mjs';

const inputErrors = new Map([
    ['issuer cannot be empty', 'Enter an issuer.'],
    ['an MSP with this issuer already exists', 'An MSP with this issuer already exists.'],
    ['the key is not a JSON Web Key', 'Paste a valid JSON Web Key.'],
    ['the key contains a private key; register the public key only', 'Paste the public key only.'],
    ['the key must be an Ed25519 key (kty OKP, crv Ed25519)', 'Paste an Ed25519 public key.'],
    ['the key must be for the EdDSA algorithm', 'Use a key for the EdDSA algorithm.'],
    ['the key needs a key ID (kid)', 'Enter a key ID (kid).'],
    ['the public key (x) must be 32 bytes in base64url', 'The public key (x) must encode 32 bytes in base64url.'],
    ['the public key is a known weak key; ask the MSP for its real public key', 'This key is weak. Ask the MSP for a different public key.'],
    ['invalid Ed25519 public key', 'Invalid Ed25519 public key. Check the key with the MSP.'],
    ['this MSP already has a key with that key ID; a key ID cannot be registered twice', 'This MSP has already used this key ID.'],
    ['this MSP already has this public key under another key ID; a public key cannot be registered twice', 'This MSP has already registered this public key.'],
]);

customElements.define('pdp-msp-allowlist', class PDPMSPAllowlist extends LitElement {
    static properties = {
        audience: { type: String },
        msps: { type: Array },
        loading: { type: Boolean },
        // Only a fresh list can be used for management actions.
        loaded: { type: Boolean },
        error: { type: String },
        // Open dialog: { kind: 'add-msp' | 'permissions' | 'add-key', msp, ...fields }.
        dialog: { type: Object },
        dialogError: { type: String },
        busy: { type: Boolean },
    };

    static styles = css`
        :host { display: block; }
        dialog::backdrop { background: rgba(0,0,0,0.6); }
        dialog {
          padding: 0; border: 0;
          background: #1f1f1f; color: #fff; border-radius: .5rem; width: 40rem; max-width: 95vw;
          box-shadow: 0 1rem 3rem rgba(0,0,0,.3);
        }
        .modal-header, .modal-footer { padding: 1rem 1.25rem; }
        .modal-header { border-bottom: 1px solid var(--color-border-subtle); }
        .modal-footer { border-top: 1px solid var(--color-border-subtle); }
        .modal-body { padding: 1rem 1.25rem; }
        .close-btn { background: transparent; border: 0; color: #aaa; font-size: 1.5rem; line-height: 1; }
        .badge { font-size: .85rem; }
        .key-row { display: flex; align-items: center; gap: .5rem; margin-bottom: .35rem; }
        button.btn-outline-success {
          --bs-btn-color: var(--color-success-fg);
          --bs-btn-border-color: var(--color-success-fg);
        }
        textarea.form-control { font-family: monospace; min-height: 9rem; }
    `;

    constructor() {
        super();
        this.audience = '';
        this.msps = [];
        this.loading = false;
        this.loaded = false;
        this.error = '';
        this.dialog = null;
        this.dialogError = '';
        this.busy = false;
        // A drag that starts inside a dialog and ends on the backdrop also clicks the backdrop.
        this.backdropPressed = false;
        this.load();
    }

    async load(failureMessage = 'Could not load the MSP list. Please try again.') {
        if (this.loading) return;
        this.loading = true;
        this.loaded = false;
        this.error = '';
        try {
            const res = await RPCCall('PDPMSPList', []);
            this.audience = res?.audience || '';
            this.msps = Array.isArray(res?.msps) ? res.msps : [];
            this.loaded = true;
        } catch {
            this.error = failureMessage;
        } finally {
            this.loading = false;
        }
    }

    async open(dialog) {
        this.dialog = dialog;
        this.dialogError = '';
        await this.updateComplete;
        this.renderRoot.querySelector('dialog').showModal();
    }

    close() {
        if (this.busy) return;
        this.renderRoot.querySelector('dialog')?.close();
        this.dialog = null;
        this.dialogError = '';
        this.backdropPressed = false;
        if (!this.loaded) this.renderRoot.querySelector('h2').focus();
    }

    handleDialogKeydown(e) {
        if (e.key !== 'Tab') return;
        const first = e.currentTarget.querySelector('.close-btn');
        const last = e.currentTarget.querySelector('[type="submit"]');
        if (e.target === (e.shiftKey ? first : last)) {
            e.preventDefault();
            (e.shiftKey ? last : first).focus();
        }
    }

    async call(method, params) {
        if (this.busy || !this.loaded) return;
        this.dialogError = '';
        this.busy = true;
        try {
            await RPCCall(method, params);
        } catch (e) {
            const message = inputErrors.get(e?.message);
            if (this.dialog && message) {
                this.dialogError = message;
            } else if (method === 'PDPMSPRestoreKey' && e?.message === 'key not found or already active') {
                this.error = "The key's status has changed. Reload the list and try again.";
            } else {
                this.error = 'Could not confirm whether the changes were saved. Reload the list before trying again.';
            }
        } finally {
            this.busy = false;
        }
        if (this.dialogError) {
            await this.updateComplete;
            this.renderRoot.querySelector('dialog[open] [autofocus]')?.focus();
            return;
        }
        this.loaded = false;
        this.close();
        if (!this.error) await this.load('Changes saved, but the MSP list could not be refreshed.');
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
        if (!confirm(`Revoke key "${key.kid}" for ${msp.issuer}?\n\nCredentials signed with this key will be rejected until you restore it.`)) {
            return;
        }
        this.call('PDPMSPRevokeKey', [key.id]);
    }

    restoreKey(msp, key) {
        if (!confirm(`Restore key "${key.kid}" for ${msp.issuer}?\n\nThis will trust the key again. Previously issued credentials may become valid again.`)) {
            return;
        }
        this.call('PDPMSPRestoreKey', [key.id]);
    }

    render() {
        return html`
            <link rel="stylesheet" href="/ux/vendor/bootstrap.min.css">
            <link rel="stylesheet" href="/ux/main.css">
            <div class="container-fluid" style="min-width: 60em;">
                <h2 tabindex="-1">Trusted MSPs</h2>
                <p class="text-muted">
                    A managed service provider (MSP) on this list can sign short-lived credentials for the operations you allow.
                </p>
                ${this.error ? html`
                    <div class="alert alert-danger" role="alert">
                        ${this.error}
                        <button class="btn btn-secondary btn-sm ms-2" @click=${() => this.load(this.error)}>Retry</button>
                    </div>` : ''}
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
                    This node could not determine the MSP audience.
                    Check the public URL configured on the node serving PDP requests.
                </div>`;
        }
        return html`
            <div class="alert alert-secondary">
                This node's MSP audience is <code>${this.audience}</code>
                <clipboard-copy .text=${this.audience}></clipboard-copy><br>
                If another node serves PDP requests, use its configured public URL as the audience.
                Include the scheme and any explicit port, but omit the path.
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
                    ? html`
                        <span class="badge bg-secondary">Revoked</span>
                        <button class="btn btn-outline-success btn-sm" ?disabled=${this.busy} @click=${() => this.restoreKey(msp, key)}>Restore</button>`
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
                    <label class="form-label" for="msp-issuer">Issuer</label>
                    <input class="form-control" id="msp-issuer" type="text" autofocus required placeholder="https://msp.example.com"
                           .value=${d.issuer} @input=${(e) => { d.issuer = e.target.value; }}>
                    <div class="form-text text-muted">The issuer value this MSP puts in its credentials. Ask the MSP for it.</div>
                </div>
                ${this.renderPermissionInputs(d)}` },
            'permissions': { title: `Permissions for ${d.msp?.issuer}`, submit: this.submitPermissions, action: 'Save', body: () =>
                this.renderPermissionInputs(d) },
            'add-key': { title: `Add key for ${d.msp?.issuer}`, submit: this.submitAddKey, action: 'Add key', body: () => html`
                <div class="mb-3">
                    <label class="form-label" for="msp-jwk">Public key (JSON Web Key)</label>
                    <textarea class="form-control" id="msp-jwk" autofocus required spellcheck="false"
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
            <dialog aria-labelledby="msp-dialog-title" closedby=${this.busy ? 'none' : 'closerequest'}
                    @keydown=${this.handleDialogKeydown}
                    @cancel=${(e) => { e.preventDefault(); this.close(); }}
                    @mousedown=${(e) => { this.backdropPressed = e.target === e.currentTarget; }}
                    @click=${(e) => { if (this.backdropPressed && e.target === e.currentTarget) this.close(); }}>
                <form @submit=${view.submit}>
                    <div class="modal-header justify-content-between">
                        <h5 id="msp-dialog-title" class="mb-0">${view.title}</h5>
                        <button type="button" class="close-btn" ?disabled=${this.busy} @click=${this.close} aria-label="Close">&times;</button>
                    </div>
                    <fieldset class="modal-body" ?disabled=${this.busy}>
                        ${this.dialogError ? html`<div class="alert alert-danger" role="alert">${this.dialogError}</div>` : ''}
                        ${view.body()}
                    </fieldset>
                    <div class="modal-footer gap-2">
                        <button type="button" class="btn btn-secondary" ?disabled=${this.busy} @click=${this.close}>Cancel</button>
                        <button type="submit" class="btn btn-primary" ?disabled=${this.busy}>${view.action}</button>
                    </div>
                </form>
            </dialog>
        `;
    }

    renderPermissionInputs(d) {
        return html`
            <div class="mb-2 form-check">
                <input class="form-check-input" type="checkbox" id="msp-witness-read"
                       .checked=${d.witnessRead} ?autofocus=${d.kind === 'permissions'}
                       @change=${(e) => { this.dialog = { ...d, witnessRead: e.target.checked, restrictedPieces: false }; }}>
                <label class="form-check-label" for="msp-witness-read">Request piece inclusion proofs</label>
            </div>
            <div class="mb-2 ms-4 form-check">
                <input class="form-check-input" type="checkbox" id="msp-restricted-pieces"
                       .checked=${d.restrictedPieces} ?disabled=${!d.witnessRead}
                       @change=${(e) => { this.dialog = { ...d, restrictedPieces: e.target.checked }; }}>
                <label class="form-check-label" for="msp-restricted-pieces">Include restricted pieces</label>
                <div class="form-text text-muted">
                    Allow this MSP to request inclusion proofs for all restricted pieces stored here without a separate grant from the data owner.
                    Each proof includes Fr32-encoded data from the piece.
                </div>
            </div>
        `;
    }
});
