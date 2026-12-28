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
      new QRious({ element: document.getElementById('qrcode'), value, size: 88 });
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
      return {
        key: 'vless', short: 'VL', label: reality ? 'VLESS Reality' : 'VLESS',
        bg: 'linear-gradient(135deg,#2563eb,#38bdf8)', fg: '#fff',
        svg: '<svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><path d="M12 3l8 4v5c0 5-3.4 8.2-8 9-4.6-.8-8-4-8-9V7l8-4z"/><path d="M8.5 9.5L12 15.5l3.5-6"/></svg>'
      };
    }
    if (raw.startsWith('vmess://')) {
      return {
        key: 'vmess', short: 'VM', label: 'VMess',
        bg: 'linear-gradient(135deg,#db2777,#f472b6)', fg: '#fff',
        svg: '<svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round"><path d="M4 7l3.5 10L12 9.5l4.5 7.5L20 7"/></svg>'
      };
    }
    if (raw.startsWith('trojan://')) {
      return {
        key: 'trojan', short: 'TR', label: 'Trojan',
        bg: 'linear-gradient(135deg,#e11d48,#fb7185)', fg: '#fff',
        svg: '<svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><circle cx="8.5" cy="12" r="3.8"/><path d="M12.3 12H21M17.5 12v3M20.5 12v2.2"/></svg>'
      };
    }
    if (raw.startsWith('ss://')) {
      return {
        key: 'ss', short: 'SS', label: 'Shadowsocks',
        bg: 'linear-gradient(135deg,#f59e0b,#f97316)', fg: '#fff',
        svg: '<svg viewBox="0 0 24 24" width="20" height="20" fill="currentColor"><path d="M2.5 11.4l18.2-7.1c.8-.3 1.6.4 1.3 1.3L16.3 21c-.3.8-1.3 1-1.9.3l-4.2-4.8-3.2 2.4c-.5.4-1.2.1-1.2-.6v-3.2l11.2-7.9-12.5 6.4-2-.9c-.8-.3-.8-1.4 0-1.3z"/></svg>'
      };
    }
    if (raw.startsWith('hysteria2://') || raw.startsWith('hy2://')) {
      return {
        key: 'hy2', short: 'H2', label: 'Hysteria2',
        bg: 'linear-gradient(135deg,#0891b2,#22d3ee)', fg: '#fff',
        svg: '<svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><path d="M10 13a5 5 0 0 0 7.1 0l2.8-2.8a5 5 0 0 0-7.1-7.1L11.3 4.6"/><path d="M14 11a5 5 0 0 0-7.1 0L4.1 13.8a5 5 0 0 0 7.1 7.1l1.5-1.5"/></svg>'
      };
    }
    if (raw.startsWith('tuic://')) {
      return {
        key: 'tuic', short: 'TU', label: 'TUIC',
        bg: 'linear-gradient(135deg,#0d9488,#2dd4bf)', fg: '#fff',
        svg: '<svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><path d="M4 8.5h13l-3-3M20 15.5H7l3 3"/></svg>'
      };
    }
    if (raw.startsWith('anytls://')) {
      return {
        key: 'anytls', short: 'AT', label: 'AnyTLS',
        bg: 'linear-gradient(135deg,#10b981,#34d399)', fg: '#fff',
        svg: '<svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M12 3l8 9-8 9-8-9 8-9z"/><path d="M8 7.5l8 9M16 7.5l-8 9"/></svg>'
      };
    }
    if (raw.startsWith('naive+https://') || raw.startsWith('naive+quic://') || raw.startsWith('naive://')) {
      return {
        key: 'naive', short: 'NV', label: 'NaiveProxy',
        bg: 'linear-gradient(135deg,#475569,#64748b)', fg: '#fff',
        svg: '<svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><path d="M4 9h14l-3-3M20 15H6l3 3"/></svg>'
      };
    }
    if (raw.startsWith('tg://')) {
      return {
        key: 'mtproto', short: 'TG', label: 'MTProto',
        bg: 'linear-gradient(135deg,#0284c7,#38bdf8)', fg: '#fff',
        svg: '<svg viewBox="0 0 24 24" width="20" height="20" fill="currentColor"><path d="M21.2 4.3L3.2 11.2c-1 .4-.9 1.8.1 2l4.5 1.4 1.7 5.3c.3.9 1.4 1.1 2 .4l2.5-2.6 4.7 3.5c.8.6 1.9.1 2.1-.8l2.5-14.6c.2-1-.8-1.9-2.1-1.5z"/></svg>'
      };
    }
    if (raw.startsWith('wireguard://')) {
      return {
        key: 'wg', short: 'WG', label: 'WireGuard',
        bg: 'linear-gradient(135deg,#991b1b,#dc2626)', fg: '#fff',
        svg: '<svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="2.1" stroke-linecap="round" stroke-linejoin="round"><path d="M12 3a8.5 8.5 0 1 1-7.4 4.3"/><path d="M12 6.8a5.2 5.2 0 1 1-4.5 2.6"/><path d="M12 10a2.2 2.2 0 1 1-2.2 2.2"/><circle cx="12" cy="12" r="1" fill="currentColor"/></svg>'
      };
    }
    if (raw.startsWith('ssh://')) {
      return {
        key: 'ssh', short: 'SH', label: 'SSH',
        bg: 'linear-gradient(135deg,#4338ca,#6366f1)', fg: '#fff',
        svg: '<svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><rect x="3" y="4" width="18" height="16" rx="2.5"/><path d="M7.5 10l3 2.3-3 2.2M12.5 14.5h4"/></svg>'
      };
    }
    return {
      key: 'link', short: 'LN', label: 'Proxy',
      bg: 'linear-gradient(135deg,#334155,#64748b)', fg: '#fff',
      svg: '<svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="9"/><path d="M3 12h18M12 3a14 14 0 0 1 0 18M12 3a14 14 0 0 0 0 18"/></svg>'
    };
  }

  function fileExt(filename) {
    const name = String(filename || '').trim();
    const dot = name.lastIndexOf('.');
    if (dot === -1 || dot === name.length - 1) return 'FILE';
    return name.slice(dot + 1).toUpperCase().slice(0, 6);
  }

  function formatBytes(bytes) {
    const n = Number(bytes);
    if (!Number.isFinite(n) || n <= 0) return '0 B';
    if (n < 1024) return Math.round(n) + ' B';
    if (n < 1024 * 1024) return (n / 1024).toFixed(1) + ' KB';
    return (n / (1024 * 1024)).toFixed(2) + ' MB';
  }

  function classifyConfigFile(filename, label, url) {
    const s = (filename + ' ' + label + ' ' + url).toLowerCase();
    if (s.includes('.ovpn') || s.includes('openvpn')) return 'openvpn';
    if (s.includes('amnezia') || s.includes('-awg-') || s.includes('_awg_') || /\bawg\b/.test(s)) return 'amneziawg';
    if (s.includes('wireguard') || s.includes('-wg-') || s.includes('_wg_') || /\bwg\b/.test(s)) return 'wireguard';
    if (s.includes('-gre-') || s.includes('_gre_') || /\bgre\b/.test(s)) return 'gre';
    if (s.includes('ikev2') || s.includes('.mobileconfig') || s.includes('.crt')) return 'ikev2';
    return 'other';
  }

  const fileProtoMeta = {
    wireguard: {
      title: 'WireGuard',
      bg: 'linear-gradient(135deg,#991b1b,#dc2626)',
      svg: '<svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="#fff" stroke-width="2.1" stroke-linecap="round" stroke-linejoin="round"><path d="M12 3a8.5 8.5 0 1 1-7.4 4.3"/><path d="M12 6.8a5.2 5.2 0 1 1-4.5 2.6"/><path d="M12 10a2.2 2.2 0 1 1-2.2 2.2"/><circle cx="12" cy="12" r="1" fill="#fff"/></svg>',
    },
    amneziawg: {
      title: 'AmneziaWG',
      bg: 'linear-gradient(135deg,#881337,#be123c)',
      svg: '<svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="#fff" stroke-width="2.1" stroke-linecap="round" stroke-linejoin="round"><path d="M12 3a8.5 8.5 0 1 1-7.4 4.3"/><path d="M12 6.8a5.2 5.2 0 1 1-4.5 2.6"/><circle cx="12" cy="12" r="1.4" fill="#fff"/></svg>',
    },
    openvpn: {
      title: 'OpenVPN',
      bg: 'linear-gradient(135deg,#ea580c,#f59e0b)',
      svg: '<svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="#fff" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="10" r="4"/><path d="M12 14v7M9 21h6"/></svg>',
    },
    gre: {
      title: 'GRE Tunnel',
      bg: 'linear-gradient(135deg,#3b82f6,#6366f1)',
      svg: '<svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="#fff" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="9"/><path d="M3 12h18M12 3a14 14 0 0 1 0 18M12 3a14 14 0 0 0 0 18"/></svg>',
    },
    ikev2: {
      title: 'IKEv2',
      bg: 'linear-gradient(135deg,#059669,#34d399)',
      svg: '<svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="#fff" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><path d="M12 3l8 4v5c0 5-3.4 8.2-8 9-4.6-.8-8-4-8-9V7l8-4z"/><path d="M12 8v4l2.5 2"/></svg>',
    },
    other: {
      title: 'Config Files',
      bg: 'linear-gradient(135deg,#334155,#64748b)',
      svg: '<svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="#fff" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><path d="M14 3H6a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V9z"/><path d="M14 3v6h6"/></svg>',
    },
  };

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
      filesModalVisible: false,
      filesModalTitle: '',
      filesModalItems: [],
      infoModalVisible: false,
      infoModalTitle: '',
      infoModalFields: [],
      infoModalFiles: [],
      configFilesByProto: { wireguard: [], amneziawg: [], openvpn: [], gre: [], ikev2: [], other: [] },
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
          new QRious({ element: elJson, value: this.app.subJsonUrl, size: 88 });
        }
        const elClash = document.getElementById('qrcode-subclash');
        if (elClash && this.app.subClashUrl) {
          new QRious({ element: elClash, value: this.app.subClashUrl, size: 88 });
        }
      } catch (e) { /* ignore */ }
      try {
        const nativeIcons = [
          { match: 'l2tp', bg: 'linear-gradient(135deg,#2563eb,#60a5fa)', svg: '<svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="#fff" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><path d="M10 13a5 5 0 0 0 7.1 0l2.8-2.8a5 5 0 0 0-7.1-7.1L11.3 4.6"/><path d="M14 11a5 5 0 0 0-7.1 0L4.1 13.8a5 5 0 0 0 7.1 7.1l1.5-1.5"/></svg>' },
          { match: 'pptp', bg: 'linear-gradient(135deg,#1d4ed8,#3b82f6)', svg: '<svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="#fff" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><path d="M10 13a5 5 0 0 0 7.1 0l2.8-2.8a5 5 0 0 0-7.1-7.1L11.3 4.6"/><path d="M14 11a5 5 0 0 0-7.1 0L4.1 13.8a5 5 0 0 0 7.1 7.1l1.5-1.5"/></svg>' },
          { match: 'openconnect', bg: 'linear-gradient(135deg,#0891b2,#22d3ee)', svg: '<svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="#fff" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><path d="M12 3l8 4v5c0 5-3.4 8.2-8 9-4.6-.8-8-4-8-9V7l8-4z"/><path d="M9 12l2 2 4-4"/></svg>' },
          { match: 'sstp', bg: 'linear-gradient(135deg,#4f46e5,#818cf8)', svg: '<svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="#fff" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><rect x="4" y="11" width="16" height="10" rx="2"/><path d="M8 11V7a4 4 0 0 1 8 0v4"/></svg>' },
          { match: 'ikev2', bg: 'linear-gradient(135deg,#059669,#34d399)', svg: '<svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="#fff" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><path d="M12 3l8 4v5c0 5-3.4 8.2-8 9-4.6-.8-8-4-8-9V7l8-4z"/><path d="M12 8v4l2.5 2"/></svg>' },
          { match: 'mtproto', bg: 'linear-gradient(135deg,#0284c7,#38bdf8)', svg: '<svg viewBox="0 0 24 24" width="18" height="18" fill="#fff"><path d="M21.2 4.3L3.2 11.2c-1 .4-.9 1.8.1 2l4.5 1.4 1.7 5.3c.3.9 1.4 1.1 2 .4l2.5-2.6 4.7 3.5c.8.6 1.9.1 2.1-.8l2.5-14.6c.2-1-.8-1.9-2.1-1.5z"/></svg>' },
          { match: 'ssh', bg: 'linear-gradient(135deg,#4338ca,#6366f1)', svg: '<svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="#fff" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><rect x="3" y="4" width="18" height="16" rx="2.5"/><path d="M7.5 10l3 2.3-3 2.2M12.5 14.5h4"/></svg>' },
          { match: 'openvpn', bg: 'linear-gradient(135deg,#ea580c,#f59e0b)', svg: '<svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="#fff" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="10" r="4"/><path d="M12 14v7M9 21h6"/></svg>' },
          { match: 'softether', bg: 'linear-gradient(135deg,#16a34a,#4ade80)', svg: '<svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="#fff" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="9"/><path d="M3 12h18M12 3a14 14 0 0 1 0 18M12 3a14 14 0 0 0 0 18"/></svg>' },
        ];
        const buckets = { wireguard: [], amneziawg: [], openvpn: [], gre: [], ikev2: [], other: [] };
        const extractLink = (a) => {
          const url = a.getAttribute('href') || '';
          const filename = a.getAttribute('download') || a.getAttribute('title') || (url.split('/').pop() || 'config');
          const label = (a.textContent || '').replace(/^↓\s*/, '').trim() || filename;
          return { url, filename, label, sizeText: '' };
        };
        this.$el.querySelectorAll('a.sub-config-btn').forEach(a => {
          const item = extractLink(a);
          if (!item.url) return;
          const bucket = classifyConfigFile(item.filename, item.label, item.url);
          buckets[bucket].push(item);
        });
        this.configFilesByProto = buckets;

        const dlLabel = (tpl && tpl.getAttribute('data-download-label')) || 'Download';
        const isRtl = (this.lang || '').toLowerCase().startsWith('fa') || (this.lang || '').toLowerCase().startsWith('ar');
        const infoLabel = isRtl ? 'مشاهده اطلاعات' : 'Info';
        const eyeSvg = '<svg viewBox="0 0 24 24" width="13" height="13" fill="none" stroke="currentColor" stroke-width="2.1" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M1 12s4-7 11-7 11 7 11 7-4 7-11 7S1 12 1 12z"/><circle cx="12" cy="12" r="3"/></svg>';

        this.$el.querySelectorAll('.sub-native-card').forEach(card => {
          const h = card.querySelector(':scope > h3');
          if (h && !h.querySelector('.sub-proto-badge')) {
            const txt = (h.textContent || '').toLowerCase();
            const hit = nativeIcons.find(i => txt.includes(i.match));
            if (hit) {
              h.style.display = 'flex';
              h.style.alignItems = 'center';
              h.style.gap = '9px';
              const badge = document.createElement('span');
              badge.className = 'sub-proto-badge';
              badge.style.background = hit.bg;
              badge.style.color = '#fff';
              badge.style.width = '30px';
              badge.style.height = '30px';
              badge.innerHTML = hit.svg;
              h.insertBefore(badge, h.firstChild);
            }
          }
          const dl = card.querySelector(':scope > dl');
          const fields = [];
          if (dl) {
            Array.from(dl.querySelectorAll('dt')).forEach(dt => {
              const dd = dt.nextElementSibling;
              if (!dd || dd.tagName !== 'DD') return;
              const label = (dt.textContent || '').trim();
              const value = (dd.textContent || '').trim();
              if (!value) return;
              const secret = /password|رمز|psk|secret|کلید|credentials|اطلاعات/i.test(label);
              fields.push({ label, value, secret, revealed: false });
            });
          }
          const links = Array.from(card.querySelectorAll('a.sub-config-btn')).map(extractLink).filter(x => x.url);
          if ((fields.length > 0 || links.length > 0) && !card.querySelector('.sub-smart-dl-bar')) {
            const bar = document.createElement('div');
            bar.className = 'sub-actions sub-smart-dl-bar';
            bar.style.marginTop = '8px';
            bar.style.gap = '6px';
            const title = (h ? h.textContent : 'Connection Info').trim();
            if (fields.length > 0) {
              const infoBtn = document.createElement('button');
              infoBtn.type = 'button';
              infoBtn.className = links.length > 0 ? 'sub-btn' : 'sub-btn sub-btn-primary';
              infoBtn.style.flex = '1';
              infoBtn.style.display = 'inline-flex';
              infoBtn.style.alignItems = 'center';
              infoBtn.style.justifyContent = 'center';
              infoBtn.style.gap = '5px';
              infoBtn.innerHTML = eyeSvg + '<span>' + infoLabel + '</span>';
              infoBtn.addEventListener('click', () => this.openInfoModal(title, fields, links));
              bar.appendChild(infoBtn);
            }
            if (links.length > 0) {
              const btn = document.createElement('button');
              btn.type = 'button';
              btn.className = 'sub-btn sub-btn-primary';
              btn.style.flex = '1';
              btn.textContent = '↓ ' + dlLabel + (links.length > 1 ? ' (' + links.length + ')' : '');
              btn.addEventListener('click', () => this.handleProtocolDownload(title, links));
              bar.appendChild(btn);
            }
            card.appendChild(bar);
          }
        });

        this.$el.querySelectorAll('.sub-file-downloads .sub-config-grid').forEach(grid => {
          if (grid.previousElementSibling && grid.previousElementSibling.classList.contains('sub-config-group-bar')) return;
          const links = Array.from(grid.querySelectorAll('a.sub-config-btn')).map(extractLink).filter(x => x.url);
          if (links.length === 0) return;
          const protoKey = classifyConfigFile(links[0].filename, links[0].label, links[0].url);
          const meta = fileProtoMeta[protoKey] || fileProtoMeta.other;
          const bar = document.createElement('div');
          bar.className = 'sub-config-group-bar';
          const left = document.createElement('div');
          left.className = 'sub-config-group-id';
          const badge = document.createElement('span');
          badge.className = 'sub-proto-badge';
          badge.style.background = meta.bg;
          badge.style.color = '#fff';
          badge.style.width = '28px';
          badge.style.height = '28px';
          badge.innerHTML = meta.svg;
          const name = document.createElement('span');
          name.className = 'sub-config-group-title';
          name.textContent = meta.title;
          left.appendChild(badge);
          left.appendChild(name);
          const btn = document.createElement('button');
          btn.type = 'button';
          btn.className = 'sub-btn sub-btn-primary';
          btn.style.minHeight = '30px';
          btn.style.fontSize = '11.5px';
          btn.textContent = '↓ ' + dlLabel + (links.length > 1 ? ' (' + links.length + ')' : '');
          btn.addEventListener('click', () => this.handleProtocolDownload(meta.title, links));
          bar.appendChild(left);
          bar.appendChild(btn);
          grid.parentNode.insertBefore(bar, grid);
        });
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
      filesForLink(link) {
        const raw = (link || '').toLowerCase();
        if (!raw.startsWith('wireguard://')) return [];
        const wgFiles = (this.configFilesByProto && this.configFilesByProto.wireguard) || [];
        if (wgFiles.length <= 1) return wgFiles;
        const fragIdx = link.indexOf('#');
        const remark = fragIdx >= 0 ? decodeURIComponent(link.slice(fragIdx + 1)).trim().toLowerCase() : '';
        if (remark) {
          const matched = wgFiles.filter(f => (f.label || '').toLowerCase().includes(remark) || (f.filename || '').toLowerCase().includes(remark));
          if (matched.length > 0) return matched;
        }
        return wgFiles;
      },
      triggerDirectDownload(file) {
        if (!file || !file.url) return;
        const a = document.createElement('a');
        a.href = file.url;
        if (file.filename) a.setAttribute('download', file.filename);
        a.style.display = 'none';
        document.body.appendChild(a);
        a.click();
        document.body.removeChild(a);
      },
      handleProtocolDownload(title, files) {
        if (!files || files.length === 0) return;
        if (files.length === 1) {
          this.triggerDirectDownload(files[0]);
          return;
        }
        this.filesModalTitle = title || 'Config Files';
        this.filesModalItems = files.map(f => ({
          url: f.url,
          filename: f.filename,
          label: f.label,
          sizeText: f.sizeText || '...',
          _src: f,
        }));
        this.filesModalVisible = true;
        this.filesModalItems.forEach(item => {
          if (item._src && item._src.sizeText) return;
          const resolveSize = (sizeBytes) => {
            const formatted = (Number.isFinite(sizeBytes) && sizeBytes > 0) ? formatBytes(sizeBytes) : '—';
            if (item._src) item._src.sizeText = formatted;
            this.$set(item, 'sizeText', formatted);
          };
          fetch(item.url, { method: 'HEAD', credentials: 'same-origin' })
            .then(res => {
              const len = parseInt(res.headers.get('content-length') || '0', 10);
              if (res.ok && len > 0) {
                resolveSize(len);
                return;
              }
              return fetch(item.url, { method: 'GET', credentials: 'same-origin' })
                .then(r => (r.ok ? r.blob() : null))
                .then(blob => resolveSize(blob ? blob.size : 0));
            })
            .catch(() => resolveSize(0));
        });
      },
      closeFilesModal() {
        this.filesModalVisible = false;
      },
      openInfoModal(title, fields, files) {
        this.infoModalTitle = title || 'Connection Info';
        this.infoModalFields = (fields || []).map(f => ({
          label: f.label,
          value: f.value,
          secret: !!f.secret,
          revealed: false,
        }));
        this.infoModalFiles = files || [];
        this.infoModalVisible = true;
      },
      toggleInfoSecret(idx) {
        const item = this.infoModalFields[idx];
        if (!item) return;
        this.$set(item, 'revealed', !item.revealed);
      },
      closeInfoModal() {
        this.infoModalVisible = false;
      },
      fileExt,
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
