(function () {
  // Vue app for Subscription page
  const el = document.getElementById('subscription-data');
  if (!el) return;
  const textarea = document.getElementById('subscription-links');
  const rawLinks = (textarea?.value || '').split('\n').filter(Boolean);

  const data = {
    sId: el.getAttribute('data-sid') || '',
    subUrl: el.getAttribute('data-sub-url') || '',
    subJsonUrl: el.getAttribute('data-subjson-url') || '',
    subClashUrl: el.getAttribute('data-subclash-url') || '',
    download: el.getAttribute('data-download') || '',
    upload: el.getAttribute('data-upload') || '',
    used: el.getAttribute('data-used') || '',
    total: el.getAttribute('data-total') || '',
    remained: el.getAttribute('data-remained') || '',
    expireMs: (parseInt(el.getAttribute('data-expire') || '0', 10) || 0) * 1000,
    lastOnlineMs: (parseInt(el.getAttribute('data-lastonline') || '0', 10) || 0),
    downloadByte: parseInt(el.getAttribute('data-downloadbyte') || '0', 10) || 0,
    uploadByte: parseInt(el.getAttribute('data-uploadbyte') || '0', 10) || 0,
    totalByte: parseInt(el.getAttribute('data-totalbyte') || '0', 10) || 0,
    enabled: el.getAttribute('data-enabled') !== 'false',
    datepicker: el.getAttribute('data-datepicker') || 'gregorian',
  };

  // Normalize lastOnline to milliseconds if it looks like seconds
  if (data.lastOnlineMs && data.lastOnlineMs < 10_000_000_000) {
    data.lastOnlineMs *= 1000;
  }

  function renderLink(item) {
    return (
      Vue.h('a-list-item', {}, [
        Vue.h('a-space', { props: { size: 'small' } }, [
          Vue.h('a-button', { props: { size: 'small' }, on: { click: () => copy(item) } }, [Vue.h('a-icon', { props: { type: 'copy' } })]),
          Vue.h('span', { class: 'break-all' }, item)
        ])
      ])
    );
  }

  function copy(text) {
    ClipboardManager.copyText(text).then(ok => {
      const messageType = ok ? 'success' : 'error';
      Vue.prototype.$message[messageType](ok ? 'Copied' : 'Copy failed');
    });
  }

  function open(url) {
    window.location.href = url;
  }

  function drawQR(value) {
    try {
      new QRious({ element: document.getElementById('qrcode'), value, size: 220 });
    } catch (e) {
      console.warn(e);
    }
  }

  // Try to extract a human label (email/ps) from different link types
  function linkName(link, idx) {
    try {
      const fragment = link.indexOf('#');
      if (fragment >= 0 && fragment < link.length - 1) return decodeURIComponent(link.slice(fragment + 1));
      if (link.startsWith('vmess://')) {
        const encoded = atob(link.slice('vmess://'.length));
        const json = JSON.parse(new TextDecoder().decode(Uint8Array.from(encoded, char => char.charCodeAt(0))));
        if (json.ps) return json.ps;
        if (json.add && json.id) return json.add; // fallback host
      } else if (link.startsWith('vless://') || link.startsWith('trojan://')) {
        const qIdx = link.indexOf('?');
        if (qIdx !== -1) {
          const qs = new URL('http://x/?' + link.substring(qIdx + 1, fragment !== -1 ? fragment : undefined)).searchParams;
          if (qs.get('remark')) return qs.get('remark');
          if (qs.get('email')) return qs.get('email');
        }
        const at = link.indexOf('@');
        const protSep = link.indexOf('://');
        if (at !== -1 && protSep !== -1) return link.substring(protSep + 3, at);
      } else if (link.startsWith('tg://')) {
        // tg://proxy?server=HOST&port=..&secret=.. -> label with the server host.
        const qs = new URL('http://x/?' + link.substring(link.indexOf('?') + 1)).searchParams;
        const host = qs.get('server');
        return host ? 'MTProto (' + host + ')' : 'MTProto';
      } else if (link.startsWith('ssh://')) {
        // ssh://base64(user:pass@host:port)[#label] -> prefer the #label, else the host.
        const decoded = atob(link.substring('ssh://'.length));
        const at = decoded.lastIndexOf('@');
        return 'SSH' + (at !== -1 ? ' (' + decoded.substring(at + 1) + ')' : '');
      } else if (link.startsWith('wireguard://')) {
        // wg-c/awg: wireguard://<privkey>@host:port?..#remark -> the remark names the
        // device; fall back to the endpoint so a link without one still reads.
        const at = link.indexOf('@');
        const qIdx = link.indexOf('?');
        return at !== -1 ? 'WireGuard (' + link.substring(at + 1, qIdx === -1 ? undefined : qIdx) + ')'
                         : 'WireGuard';
      }
    } catch (e) { /* ignore and fallback */ }
    return 'Link ' + (idx + 1);
  }

  function linkProto(link) {
    const raw = (link || '').toLowerCase();
    if (raw.startsWith('vless://')) {
      const reality = raw.includes('security=reality');
      return { key: 'vless', short: 'VL', label: reality ? 'VLESS Reality' : 'VLESS', bg: 'linear-gradient(135deg,#2563eb,#38bdf8)', fg: '#fff' };
    }
    if (raw.startsWith('vmess://')) {
      return { key: 'vmess', short: 'VM', label: 'VMess', bg: 'linear-gradient(135deg,#db2777,#f472b6)', fg: '#fff' };
    }
    if (raw.startsWith('trojan://')) {
      return { key: 'trojan', short: 'TR', label: 'Trojan', bg: 'linear-gradient(135deg,#dc2626,#fb7185)', fg: '#fff' };
    }
    if (raw.startsWith('ss://')) {
      return { key: 'ss', short: 'SS', label: 'Shadowsocks', bg: 'linear-gradient(135deg,#d97706,#fbbf24)', fg: '#1a1203' };
    }
    if (raw.startsWith('hysteria2://') || raw.startsWith('hy2://')) {
      return { key: 'hy2', short: 'H2', label: 'Hysteria2', bg: 'linear-gradient(135deg,#0891b2,#22d3ee)', fg: '#04232a' };
    }
    if (raw.startsWith('tuic://')) {
      return { key: 'tuic', short: 'TU', label: 'TUIC', bg: 'linear-gradient(135deg,#059669,#34d399)', fg: '#042419' };
    }
    if (raw.startsWith('anytls://')) {
      return { key: 'anytls', short: 'AT', label: 'AnyTLS', bg: 'linear-gradient(135deg,#16a34a,#4ade80)', fg: '#052410' };
    }
    if (raw.startsWith('naive+https://') || raw.startsWith('naive+quic://') || raw.startsWith('naive://')) {
      return { key: 'naive', short: 'NV', label: 'Naive', bg: 'linear-gradient(135deg,#4f46e5,#818cf8)', fg: '#fff' };
    }
    if (raw.startsWith('tg://')) {
      return { key: 'mtproto', short: 'TG', label: 'MTProto', bg: 'linear-gradient(135deg,#0284c7,#38bdf8)', fg: '#fff' };
    }
    if (raw.startsWith('wireguard://')) {
      return { key: 'wg', short: 'WG', label: 'WireGuard', bg: 'linear-gradient(135deg,#991b1b,#ef4444)', fg: '#fff' };
    }
    if (raw.startsWith('ssh://')) {
      return { key: 'ssh', short: 'SH', label: 'SSH', bg: 'linear-gradient(135deg,#0f766e,#2dd4bf)', fg: '#032420' };
    }
    return { key: 'link', short: 'LN', label: 'Proxy', bg: 'linear-gradient(135deg,#334155,#64748b)', fg: '#fff' };
  }

  const app = new Vue({
    delimiters: ['[[', ']]'],
    el: '#app',
    data: {
      themeSwitcher,
      app: data,
      links: rawLinks,
      lang: document.documentElement.lang,
      viewportWidth: (typeof window !== 'undefined' ? window.innerWidth : 1024),
      qrModalVisible: false,
      qrModalTitle: '',
      qrModalValue: '',
    },
    async mounted() {
      const tpl = document.getElementById('subscription-data');
      const sj = tpl ? tpl.getAttribute('data-subjson-url') : '';
      const sc = tpl ? tpl.getAttribute('data-subclash-url') : '';
      if (sj) this.app.subJsonUrl = sj;
      if (sc) this.app.subClashUrl = sc;
      drawQR(this.app.subUrl);
      try {
        const elJson = document.getElementById('qrcode-subjson');
        if (elJson && this.app.subJsonUrl) {
          new QRious({ element: elJson, value: this.app.subJsonUrl, size: 220 });
        }
        const elClash = document.getElementById('qrcode-subclash');
        if (elClash && this.app.subClashUrl) {
          new QRious({ element: elClash, value: this.app.subClashUrl, size: 220 });
        }
      } catch (e) { /* ignore */ }
      this._onResize = () => { this.viewportWidth = window.innerWidth; };
      window.addEventListener('resize', this._onResize);
      this._onQrClick = (event) => {
        const btn = event.target && event.target.closest ? event.target.closest('[data-qr-value]') : null;
        if (!btn) return;
        const val = btn.getAttribute('data-qr-value') || '';
        if (!val) return;
        const title = btn.getAttribute('data-qr-title') || 'QR Code';
        this.showQrModal(val, title);
      };
      this.$el.addEventListener('click', this._onQrClick);
    },
    beforeDestroy() {
      if (this._onResize) window.removeEventListener('resize', this._onResize);
      if (this._onQrClick && this.$el) this.$el.removeEventListener('click', this._onQrClick);
    },
    computed: {
      isMobile() {
        return this.viewportWidth < 576;
      },
      isActive() {
        const now = Date.now();
        const expiryOk = !this.app.expireMs || this.app.expireMs > now;
        const trafficOk = !this.app.totalByte || (this.app.uploadByte + this.app.downloadByte) < this.app.totalByte;
        return this.app.enabled && expiryOk && trafficOk;
      },
      usagePercent() {
        if (!this.app.totalByte || this.app.totalByte <= 0) return 0;
        const pct = Math.round(((this.app.uploadByte + this.app.downloadByte) / this.app.totalByte) * 100);
        return Math.max(0, Math.min(100, pct));
      },
    },
    methods: {
      setSubscriptionLanguage(lang) {
        const page = new URL(window.location.href);
        page.searchParams.set('lang', lang);
        window.location.assign(page.href);
      },
      showQrModal(value, title) {
        this.qrModalValue = value;
        this.qrModalTitle = title || 'QR Code';
        this.qrModalVisible = true;
        this.$nextTick(() => {
          const canvas = document.getElementById('qrcode-modal');
          if (!canvas) return;
          try {
            new QRious({ element: canvas, value, size: 220 });
          } catch (e) {
            console.warn(e);
          }
        });
      },
      closeQrModal() {
        this.qrModalVisible = false;
      },
      renderLink,
      copy,
      open,
      linkName,
      linkProto,
      i18nLabel(key) {
        return '{{ i18n "' + key + '" }}';
      },
    },
  });
})();
