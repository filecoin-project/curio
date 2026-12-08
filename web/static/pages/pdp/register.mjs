import {css, html, LitElement} from 'https://cdn.jsdelivr.net/gh/lit/dist@3/all/lit-all.min.js';
import RPCCall from '/lib/jsonrpc.mjs';

customElements.define('fs-registry-info', class FSRegistryInfo extends LitElement {
    static properties = {
        status: { type: Object },
        loading: { type: Boolean },
        error: { type: String },

        // modal toggles
        showRegisterModal: { type: Boolean },
        showUpdateModal: { type: Boolean },
        showUpdatePDPModal: { type: Boolean },
        showDeregisterModal: { type: Boolean },

        // service form state
        name: { type: String },
        description: { type: String },
        location: { type: String },
        capacityGiB: { type: String },
        contactEmail: { type: String },
        useExternalPayee: { type: Boolean },
        payeeAddress: { type: String },
        registering: { type: Boolean },

        // PDP update state
        pdpServiceURL: { type: String },
        pdpIpniPiece: { type: Boolean },
        pdpIpniIpfs: { type: Boolean },

        // deregister confirmation input
        deregisterConfirmation: { type: String },

        keyStatus: { type: Object },
        keyStatusLoading: { type: Boolean },

        capabilities: { type: Object },

    };

    static styles = css`
        .modal-backdrop {
          position: fixed; inset: 0; background: rgba(0,0,0,0.6);
          display: flex; align-items: center; justify-content: center; z-index: 1050;
        }
        .modal-backdrop.scrollable {
          align-items: flex-start;
          overflow-y: auto;
          padding: 1rem 0;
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
        .kv-table th { width: 28%; }
        .badge { font-size: .85rem; }
        .muted { color: #9aa0a6; }
        .capability-item {
          display: flex;
          justify-content: space-between;
          align-items: flex-start;
          gap: .5rem;
          flex-wrap: wrap;
        }
        .capability-item-text {
          flex: 1 1 12rem;
          min-width: 0;
          white-space: normal;
          overflow-wrap: anywhere;
          word-break: break-word;
        }
        .capability-item-actions {
          display: flex;
          gap: .35rem;
          flex: 0 0 auto;
        }
         `;

    constructor() {
        super();
        this.status = null;
        this.loading = true;
        this.error = '';

        this.showRegisterModal = false;
        this.showUpdateModal = false;
        this.showUpdatePDPModal = false;

        this.name = '';
        this.description = '';
        this.location = '';
        this.capacityGiB = '';
        this.contactEmail = '';
        this.useExternalPayee = false;
        this.payeeAddress = '';
        this.registering = false;

        // PDP update state
        this.pdpServiceURL = '';
        this.pdpIpniPiece = true;
        this.pdpIpniIpfs = true;

        this.capabilities = {};

        this.deregisterConfirmation = '';

        this.keyStatus = { configured: false };
        this.keyStatusLoading = true;

        this.loadKeyStatus();
        this.loadStatus();
    }

    async loadKeyStatus() {
        this.keyStatusLoading = true;
        try {
            this.keyStatus = await RPCCall('PDPKeyStatus', []);
        } catch (e) {
            console.error('PDPKeyStatus error:', e);
            this.keyStatus = { configured: false };
        } finally {
            this.keyStatusLoading = false;
        }
    }

    async loadStatus() {
        this.loading = true;
        this.error = '';
        try {
            const s = await RPCCall('FSRegistryStatus', []);
            this.status = s ?? null;
            if (this.status && typeof this.status === 'object') {
                this.status.capabilities = this.status.capabilities || {};
            }
        } catch (e) {
            console.error('FSRegistryStatus error:', e);
            this.error = e?.message || String(e);
            this.status = null;
        } finally {
            this.loading = false;
        }
    }

    openRegister() {
        this.name = '';
        this.description = '';
        this.location = '';
        this.capacityGiB = '';
        this.contactEmail = '';
        this.useExternalPayee = false;
        this.payeeAddress = '';
        this.showRegisterModal = true;
    }
    closeRegister() {
        if (!this.registering) this.showRegisterModal = false;
    }

    parsePositiveInteger(value) {
        const trimmed = String(value ?? '').trim();
        if (trimmed === '') return null;
        const parsed = Number(trimmed);
        return Number.isSafeInteger(parsed) && parsed > 0 ? parsed : null;
    }

    async submitRegister(e) {
        e.preventDefault();
        if (this.registering) return;
        const name = this.name.trim();
        const description = this.description.trim();
        const location = this.location.trim();
        const capacityGiB = this.parsePositiveInteger(this.capacityGiB);
        const contactEmail = this.contactEmail.trim();

        if (!name || !description || !location) {
            alert('Please fill all fields (name, description, location, storage capacity).');
            return;
        }
        if (capacityGiB === null || capacityGiB < 100) {
            alert('Storage capacity must be a whole number of GiB, at least 100.');
            return;
        }

        if (!this.isValidLocation(location)) {
            alert('Location must be in the format: "C=US;ST=California;L=San Francisco".');
            return;
        }

        this.registering = true;
        try {
            const params = [name, description, location, capacityGiB, contactEmail];
            if (this.useExternalPayee) {
                await RPCCall('FSRegisterWithPayee', [...params, this.payeeAddress.trim()]);
            } else {
                await RPCCall('FSRegister', params);
            }
            this.showRegisterModal = false;
            await this.loadStatus();
            alert('Registration submitted. Wait a few epochs for on-chain confirmation.');
        } catch (err) {
            console.error('FSRegister failed:', err);
            alert('Register failed: ' + (err?.message || err));
        } finally {
            this.registering = false;
        }
    }

    openUpdate() {
        this.name = this.status?.name || '';
        this.description = this.status?.description || '';
        this.showUpdateModal = true;
    }
    closeUpdate() { this.showUpdateModal = false; }

    async submitUpdate(e) {
        e.preventDefault();
        const name = this.name.trim();
        const description = this.description.trim();
        if (!name || !description) {
            alert('Please fill name and description.');
            return;
        }
        try {
            await RPCCall('FSUpdateProvider', [name, description]);
            this.showUpdateModal = false;
            await this.loadStatus();
            alert('Provider updated successfully. Please wait for the 5 epochs to see the updated status.');
        } catch (err) {
            console.error('FSUpdateProvider failed:', err);
            alert('Update failed: ' + (err?.message || err));
        }
    }

    openDeregisterModal() {
        this.deregisterConfirmation = ''; // Reset confirmation input
        this.showDeregisterModal = true;
    }

    closeDeregisterModal() {
        this.showDeregisterModal = false;
    }

    async submitDeregister(e) {
        e.preventDefault();

        if (this.deregisterConfirmation.trim().toLowerCase() !== 'deregister') {
            alert('You must type "deregister" to confirm removal.');
            return;
        }

        try {
            await RPCCall('FSDeregister', []); // Call backend deregister method
            this.showDeregisterModal = false;
            await this.loadStatus(); // Reload status to reflect deregistration
            alert('Provider deregistered successfully. Please wait for the 5 epochs to see the updated status.');
        } catch (err) {
            console.error('FSDeregister failed:', err);
            alert('Deregistration failed: ' + (err?.message || err));
        }
    }

    addCapability() {
        const key = prompt('Enter capability key:');
        if (key) {
            if (this.capabilities[key]) {
                alert('This key already exists.');
                return;
            }
            const value = prompt('Enter capability value:');
            this.capabilities = {...this.capabilities, [key]: value};
        }
    }

    editCapability(key) {
        const value = prompt(`Edit value for key "${key}":`, this.capabilities[key]);
        if (value === null) return;
        this.capabilities = {...this.capabilities, [key]: value};
    }

    removeCapability(key) {
        if (confirm(`Are you sure you want to remove the capability "${key}"?`)) {
            const { [key]: _, ...updatedCapabilities } = this.capabilities;
            this.capabilities = updatedCapabilities;
        }
    }

    openUpdatePDP() {
        const pdp = this.status?.pdp_service || {};
        this.pdpServiceURL = pdp.service_url || '';
        this.pdpIpniPiece = pdp.ipni_piece || false;
        this.pdpIpniIpfs = pdp.ipni_ipfs || false;
        this.location = pdp.location || '';
        this.capacityGiB = String(pdp.capacity_gib || '');
        this.contactEmail = pdp.contact_email || '';
        this.capabilities = this.status?.capabilities || {};
        this.showUpdatePDPModal = true;
    }

    closeUpdatePDP() {
        this.showUpdatePDPModal = false;
    }

    isValidLocation(location) {
        // Regular expression for the format "C=US;ST=California;L=San Francisco"
        const regex = /^C=[A-Z]{2}(;ST=[\w\s]+)?(;L=[\w\s]+)?$/;
        return regex.test(location);
    }

    async submitUpdatePDP(e) {
        e.preventDefault();

        const capacityGiB = this.parsePositiveInteger(this.capacityGiB);
        const pdpOffering = {
            service_url: this.pdpServiceURL.trim(),
            location: this.location.trim(),
            capacity_gib: capacityGiB,
            contact_email: this.contactEmail.trim(),
        };

        // Validate location format
        if (!this.isValidLocation(pdpOffering.location)) {
            alert('Location must be in the format: "C=US;ST=California;L=San Francisco".');
            return;
        }

        // Validate fields
        if (!pdpOffering.service_url || !pdpOffering.location) {
            alert('Please provide all required fields with valid data.');
            return;
        }
        if (pdpOffering.capacity_gib === null || pdpOffering.capacity_gib < 100) {
            alert('Storage capacity must be a whole number of GiB, at least 100.');
            return;
        }

        try {
            await RPCCall('FSUpdatePDP', [pdpOffering, this.capabilities]);
            this.showUpdatePDPModal = false;
            await this.loadStatus(); // Refresh status
            alert('PDP Offering updated successfully. Please wait for the 5 epochs to see the updated status.');
        } catch (err) {
            console.error('FSUpdatePDP failed:', err);
            alert('Update failed: ' + (err?.message || err));
        }
    }

    // Shared PDP contract fields used by register and update offering forms.
    // includeServiceURL is true for updates; registration derives the URL from HTTP config.
    renderPDPContractFields({ includeServiceURL = false } = {}) {
        return html`
            ${includeServiceURL ? html`
                <div class="mb-3">
                    <label class="form-label">Service URL</label>
                    <input
                            class="form-control"
                            .value=${this.pdpServiceURL}
                            @input=${e => this.pdpServiceURL = e.target.value}
                            required
                    />
                </div>
            ` : ''}
            <div class="mb-3">
                <label class="form-label">Location</label>
                <input class="form-control" .value=${this.location}
                       @input=${e => this.location = e.target.value} required />
                <div class="form-text text-warning">Location must be in format "C=US;ST=California;L=San Francisco"</div>
            </div>
            <div class="mb-3">
                <label class="form-label">Storage Capacity (GiB)</label>
                <input class="form-control" type="number" min="100" step="1" .value=${this.capacityGiB}
                       @input=${e => this.capacityGiB = e.target.value} required />
            </div>
            <div class="mb-3">
                <label class="form-label">Contact info (email)</label>
                <input class="form-control" type="email" .value=${this.contactEmail}
                       @input=${e => this.contactEmail = e.target.value}
                       placeholder="optional" />
                <div class="form-text text-muted">Optional. Posted on-chain as capability key contactEmail so Filecoin Onchain Cloud (FOC) development can share updates with you.</div>
            </div>
        `;
    }

    renderKV(label, value) {
        return html`
            <tr>
                <th class="text-light">${label}</th>
                <td class="text-light">${value ?? html`<span class="muted">—</span>`}</td>
            </tr>
        `;
    }

    renderCapabilities(cap) {
        const entries = Object.entries(cap || {});
        if (!entries.length) return html`<span class="muted">None</span>`;
        return html`${entries.map(([k, v]) => html`
            <span class="badge bg-secondary me-2 mb-2">${k}: ${v}</span>
        `)}`;
    }

    renderPDP(pdp, capabilities) {
        if (!pdp) return html`<span class="muted">None</span>`;
        return html`
            <table class="table table-dark table-striped table-bordered mb-0">
                <tbody>
                ${this.renderKV('Service URL', pdp.service_url)}
                ${this.renderKV('Storage Capacity (GiB)', pdp.capacity_gib)}
                ${this.renderKV('Location', pdp.location)}
                ${this.renderKV('Contact info (email)', pdp.contact_email)}
                ${this.renderKV('Capabilities', this.renderCapabilities(capabilities))}
                </tbody>
            </table>
        `;
    }

    render() {
        return html`
            <link rel="stylesheet" href="/ux/vendor/bootstrap.min.css">
            <link rel="stylesheet" href="/ux/main.css" onload="document.body.style.visibility = 'initial'">
            <p></p>

            <div class="container-fluid" style="min-width: 70em">
                <h2 class="mb-3">Filecoin Service Registry</h2>

                ${this.keyStatusLoading ? '' : !this.keyStatus?.configured ? html`
                    <div class="alert alert-danger">
                        PDP wallet not configured. Create or import a key on the Wallets page before registering.
                    </div>
                ` : !this.keyStatus?.balanceKnown ? html`
                    <div class="alert alert-warning">
                        PDP wallet balance could not be fetched from the chain right now.
                        Address: <code>${this.keyStatus.address}</code>
                    </div>
                ` : !this.keyStatus?.funded ? html`
                    <div class="alert alert-warning">
                        PDP wallet has no funds. Send FIL/tFIL to
                        <code>${this.keyStatus.address}</code>
                        before registering.
                    </div>
                ` : ''}

                ${this.loading ? html`
                    <div class="d-flex align-items-center">
                        <div class="spinner-border me-2" role="status" aria-hidden="true"></div>
                        <span>Loading status…</span>
                    </div>
                ` : this.error ? html`
                    <div class="alert alert-danger">Failed to load status: ${this.error}</div>
                ` : html`${this.status === null ? html`
                    <div class="alert alert-warning">This provider is not registered.</div>
                    <button class="btn btn-primary" @click=${this.openRegister}
                            ?disabled=${!this.keyStatus?.configured || !this.keyStatus?.funded}>Register Provider</button>
                ` : html`
                    <div class="card bg-dark text-light mb-3">
                        <div class="card-header">Current Status</div>
                        <div class="card-body p-0">
                            <table class="table table-dark table-striped table-bordered mb-0 kv-table">
                                <tbody>
                                ${this.renderKV('Address', this.status.address)}
                                ${this.renderKV('ID', this.status.id)}
                                ${this.renderKV('Active', String(!!this.status.status))}
                                ${this.renderKV('Name', this.status.name)}
                                ${this.renderKV('Description', this.status.description)}
                                ${this.renderKV('Payee', this.status.payee)}
                                <tr>
                                    <th class="text-light">PDP Service</th>
                                    <td class="text-light">
                                        ${this.renderPDP(this.status.pdp_service, this.status.capabilities)}
                                    </td>
                                </tr>
                                </tbody>
                            </table>
                        </div>
                    </div>

                    <button class="btn btn-primary me-2" @click=${this.openUpdate}>Update Details</button>
                    <button class="btn btn-primary me-2" @click=${this.openUpdatePDP}>Update PDP Offering</button>
                    ${this.status !== null ? html`<button class="btn btn-danger me-2" @click=${this.openDeregisterModal}>Deregister Provider</button>` : ''}
                    <p></p>
                `}`}

                ${this.showRegisterModal ? html`
                    <div class="modal-backdrop ${this.useExternalPayee ? 'scrollable' : ''}" @click=${(e)=>{ if(e.target===e.currentTarget) this.closeRegister(); }}>
                        <div class="modal-card">
                            <div class="modal-header d-flex justify-content-between align-items-center">
                                <h5 class="m-0">Register Provider</h5>
                                <button class="close-btn" @click=${this.closeRegister} aria-label="Close" ?disabled=${this.registering}>&times;</button>
                            </div>
                            <form @submit=${this.submitRegister}>
                                <div class="modal-body">
                                    <div class="mb-3">
                                        <label class="form-label">Name</label>
                                        <input class="form-control" .value=${this.name}
                                               @input=${e=>this.name=e.target.value} required />
                                    </div>
                                    <div class="mb-3">
                                        <label class="form-label">Description</label>
                                        <textarea class="form-control" rows="3" .value=${this.description}
                                                  @input=${e=>this.description=e.target.value} required></textarea>
                                    </div>
                                    ${this.renderPDPContractFields()}
                                    <div class="form-check">
                                        <input id="external-payee" class="form-check-input" type="checkbox"
                                               .checked=${this.useExternalPayee} ?disabled=${this.registering}
                                               @change=${e => this.useExternalPayee = e.target.checked} />
                                        <label class="form-check-label" for="external-payee">Use an external payee wallet</label>
                                    </div>
                                    ${this.useExternalPayee ? html`
                                        <div class="mt-2">
                                            <label class="form-label" for="payee-address">Payee wallet address</label>
                                            <input id="payee-address" class="form-control" .value=${this.payeeAddress}
                                                   @input=${e => this.payeeAddress = e.target.value}
                                                   pattern="\\s*0x[0-9a-fA-F]{40}\\s*" placeholder="0x…" required
                                                   autocomplete="off" spellcheck="false" aria-describedby="payee-hint"
                                                   ?disabled=${this.registering} />
                                            <div class="form-text" id="payee-hint">Enter the public 0x address of your external wallet, such as a Ledger. Its private key stays in your wallet. The payee receives payments and can change the worker.</div>
                                        </div>
                                    ` : html`<div class="form-text">The PDP worker wallet will receive payments.</div>`}
                                </div>
                                <div class="modal-footer">
                                    <button type="button" class="btn btn-secondary" @click=${this.closeRegister} ?disabled=${this.registering}>Cancel</button>
                                    <button type="submit" class="btn btn-success" ?disabled=${this.registering}>
                                        ${this.registering ? 'Registering…' : 'Register'}
                                    </button>
                                </div>
                            </form>
                        </div>
                    </div>
                ` : ''}

                ${this.showUpdateModal ? html`
                    <div class="modal-backdrop" @click=${(e)=>{ if(e.target===e.currentTarget) this.closeUpdate(); }}>
                        <div class="modal-card">
                            <div class="modal-header d-flex justify-content-between align-items-center">
                                <h5 class="m-0">Update Provider</h5>
                                <button class="close-btn" @click=${this.closeUpdate} aria-label="Close">&times;</button>
                            </div>
                            <form @submit=${this.submitUpdate}>
                                <div class="modal-body">
                                    <div class="mb-3">
                                        <label class="form-label">Name</label>
                                        <input class="form-control" .value=${this.name}
                                               @input=${e=>this.name=e.target.value} required />
                                    </div>
                                    <div class="mb-3">
                                        <label class="form-label">Description</label>
                                        <textarea class="form-control" rows="3" .value=${this.description}
                                                  @input=${e=>this.description=e.target.value} required></textarea>
                                    </div>
                                </div>
                                <div class="modal-footer">
                                    <button type="button" class="btn btn-secondary me-2" @click=${this.closeUpdate}>Cancel</button>
                                    <button type="submit" class="btn btn-success me-2">Update</button>
                                </div>
                            </form>
                        </div>
                    </div>
                ` : ''}

                ${this.showUpdatePDPModal ? html`
                    <div class="modal-backdrop scrollable" @click=${(e) => { if (e.target === e.currentTarget) this.closeUpdatePDP(); }}>
                        <div class="modal-card">
                            <div class="modal-header d-flex justify-content-between align-items-center">
                                <h5 class="m-0">Update PDP Offering</h5>
                                <button class="close-btn" @click=${this.closeUpdatePDP} aria-label="Close">&times;</button>
                            </div>
                            <form @submit=${this.submitUpdatePDP}>
                                <div class="modal-body">
                                    ${this.renderPDPContractFields({ includeServiceURL: true })}
                                    <div class="mb-3">
                                        <label class="form-label">Capabilities</label>
                                        <button type="button" class="btn btn-sm btn-primary mb-2" @click=${this.addCapability}>Add Capability</button>
                                        <ul class="list-group">
                                            ${Object.entries(this.capabilities).map(([key, value]) => html`
                                                <li class="list-group-item capability-item">
                                                    <span class="capability-item-text"><strong>${key}</strong>: ${value}</span>
                                                    <span class="capability-item-actions">
                                                        <button type="button" class="btn btn-sm btn-warning" @click=${() => this.editCapability(key)}>Edit</button>
                                                        <button type="button" class="btn btn-sm btn-danger" @click=${() => this.removeCapability(key)}>Remove</button>
                                                    </span>
                                                </li>
                                            `)}
                                        </ul>
                                    </div>
                                </div>
                                <div class="modal-footer">
                                    <button type="button" class="btn btn-secondary me-2" @click=${this.closeUpdatePDP}>Cancel</button>
                                    <button type="submit" class="btn btn-success me-2">Update PDP</button>
                                </div>
                            </form>
                        </div>
                    </div>
                ` : ''}

                ${this.showDeregisterModal ? html`
                <div class="modal-backdrop" @click=${(e) => { if (e.target === e.currentTarget) this.closeDeregisterModal(); }}>
                    <div class="modal-card">
                        <div class="modal-header d-flex justify-content-between align-items-center">
                            <h5 class="m-0">Deregister Provider</h5>
                            <button class="close-btn" @click=${this.closeDeregisterModal} aria-label="Close">&times;</button>
                        </div>
                        <form @submit=${this.submitDeregister}>
                            <div class="modal-body">
                                <p>
                                    Are you sure you want to deregister this provider? This action cannot be undone.
                                    Please type <strong>"deregister"</strong> to confirm.
                                </p>
                                <div class="mb-3">
                                    <input class="form-control"
                                           placeholder="Type 'deregister' to confirm"
                                           .value=${this.deregisterConfirmation}
                                           @input=${e => this.deregisterConfirmation = e.target.value}
                                           required />
                                </div>
                            </div>
                            <div class="modal-footer">
                                <button type="button" class="btn btn-secondary me-2" @click=${this.closeDeregisterModal}>Cancel</button>
                                <button type="submit" class="btn btn-danger me-2">Confirm Deregister</button>
                            </div>
                        </form>
                    </div>
                </div>
            ` : ''}
            </div>
        `;
    }
});
