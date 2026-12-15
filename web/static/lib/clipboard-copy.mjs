import {LitElement, html, css} from 'https://cdn.jsdelivr.net/gh/lit/dist@3/all/lit-all.min.js';

class ClipboardCopy extends LitElement {
    static properties = {
        text: { type: String },
        isCopied: { state: true },
    };

    static styles = css`
    :host {
      display: inline-block;
    }
    button {
      display: inline-flex;
      vertical-align: middle;
      background: none;
      border: 0;
      padding: 2px;
      cursor: pointer;
      margin-left: 0.5em;
      color: var(--color-text-secondary);
    }
    button:hover {
      color: var(--color-text-primary);
    }
    button.copied {
      color: var(--color-success-fg);
    }
  `;

    constructor() {
        super();
        this.text = '';
        this.isCopied = false;
    }

    render() {
        const label = this.isCopied ? 'Copied' : 'Copy to clipboard';
        return html`
            <button type="button" class=${this.isCopied ? 'copied' : ''} @click=${this._copyToClipboard}
                    aria-label=${label} title=${label}>
                <svg aria-hidden="true" width="16" height="16" viewBox="0 0 16 16" fill="none"
                     stroke="currentColor" stroke-width="1.4" stroke-linecap="round" stroke-linejoin="round">
                    <path d=${this.isCopied ? 'M2.5 8.5 6 12 13.5 4.5' : 'M5 3H3V15H13V3H11 M5 1H11V5H5Z'} />
                </svg>
            </button>
        `;
    }

    _copyToClipboard() {
        navigator.clipboard.writeText(this.text).then(() => {
            this.isCopied = true;
            clearTimeout(this._resetTimer);
            this._resetTimer = setTimeout(() => { this.isCopied = false; }, 2000);
        }).catch(err => {
            console.error('Failed to copy:', err);
        });
    }
}
customElements.define('clipboard-copy', ClipboardCopy);
