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

  const basePathAttr = el.getAttribute('data-base-path') || '/';
  const assetVerAttr = el.getAttribute('data-asset-ver') || '';
  const protoBase = (basePathAttr.endsWith('/') ? basePathAttr : basePathAttr + '/') + 'assets/img/protocols/';
  function protoImgUrl(key) {
    return protoBase + key + '.png' + (assetVerAttr ? '?' + assetVerAttr : '');
  }
  function protoImgHtml(key, alt) {
    const safeAlt = String(alt || key).replace(/"/g, '&quot;');
    return '<img class="sub-proto-badge-img" src="' + protoImgUrl(key) + '" alt="' + safeAlt + '" loading="lazy">';
  }

  function linkProto(link) {
    const raw = (link || '').toLowerCase();
    const mk = (key, short, label) => ({
      key, short, label,
      bg: 'rgba(7, 15, 29, 0.72)',
      fg: '#fff',
      svg: protoImgHtml(key, label),
    });
    if (raw.startsWith('vless://')) {
      const reality = raw.includes('security=reality');
      return mk('vless', 'VL', reality ? 'VLESS Reality' : 'VLESS');
    }
    if (raw.startsWith('vmess://')) return mk('vmess', 'VM', 'VMess');
    if (raw.startsWith('trojan://')) return mk('trojan', 'TR', 'Trojan');
    if (raw.startsWith('ss://')) return mk('ss', 'SS', 'Shadowsocks');
    if (raw.startsWith('hysteria2://') || raw.startsWith('hy2://')) return mk('hy2', 'H2', 'Hysteria2');
    if (raw.startsWith('tuic://')) return mk('tuic', 'TU', 'TUIC');
    if (raw.startsWith('anytls://')) return mk('anytls', 'AT', 'AnyTLS');
    if (raw.startsWith('naive+https://') || raw.startsWith('naive+quic://') || raw.startsWith('naive://')) return mk('naive', 'NV', 'NaiveProxy');
    if (raw.startsWith('tg://')) return mk('mtproto', 'TG', 'MTProto');
    if (raw.startsWith('wireguard://')) return mk('wg', 'WG', 'WireGuard');
    if (raw.startsWith('ssh://')) return mk('ssh', 'SH', 'SSH');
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
    wireguard: { title: 'WireGuard', bg: 'rgba(7,15,29,0.72)', svg: protoImgHtml('wg', 'WireGuard') },
    amneziawg: { title: 'AmneziaWG', bg: 'rgba(7,15,29,0.72)', svg: protoImgHtml('amneziawg', 'AmneziaWG') },
    openvpn: { title: 'OpenVPN', bg: 'rgba(7,15,29,0.72)', svg: protoImgHtml('openvpn', 'OpenVPN') },
    gre: { title: 'GRE Tunnel', bg: 'rgba(7,15,29,0.72)', svg: protoImgHtml('gre', 'GRE Tunnel') },
    ikev2: { title: 'IKEv2', bg: 'rgba(7,15,29,0.72)', svg: protoImgHtml('ikev2', 'IKEv2') },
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
      extraCardCount: 0,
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
          { match: 'l2tp', bg: 'rgba(7,15,29,0.72)', svg: protoImgHtml('l2tp', 'L2TP') },
          { match: 'pptp', bg: 'rgba(7,15,29,0.72)', svg: protoImgHtml('pptp', 'PPTP') },
          { match: 'openconnect', bg: 'rgba(7,15,29,0.72)', svg: protoImgHtml('openconnect', 'OpenConnect') },
          { match: 'sstp', bg: 'rgba(7,15,29,0.72)', svg: protoImgHtml('sstp', 'SSTP') },
          { match: 'ikev2', bg: 'rgba(7,15,29,0.72)', svg: protoImgHtml('ikev2', 'IKEv2') },
          { match: 'mtproto', bg: 'rgba(7,15,29,0.72)', svg: protoImgHtml('mtproto', 'MTProto') },
          { match: 'ssh', bg: 'rgba(7,15,29,0.72)', svg: protoImgHtml('ssh', 'SSH') },
          { match: 'openvpn', bg: 'rgba(7,15,29,0.72)', svg: protoImgHtml('openvpn', 'OpenVPN') },
          { match: 'softether', bg: 'rgba(7,15,29,0.72)', svg: protoImgHtml('softether', 'SoftEther') },
          { match: 'amnezia', bg: 'rgba(7,15,29,0.72)', svg: protoImgHtml('amneziawg', 'AmneziaWG') },
          { match: 'wireguard', bg: 'rgba(7,15,29,0.72)', svg: protoImgHtml('wg', 'WireGuard') },
          { match: 'gre', bg: 'rgba(7,15,29,0.72)', svg: protoImgHtml('gre', 'GRE') },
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
        const eyeSvg = '<svg viewBox="0 0 24 24" width="12" height="12" fill="none" stroke="currentColor" stroke-width="2.1" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M1 12s4-7 11-7 11 7 11 7-4 7-11 7S1 12 1 12z"/><circle cx="12" cy="12" r="3"/></svg>';
        const dlSvg = '<svg viewBox="0 0 24 24" width="12" height="12" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M12 3v12m0 0l-4-4m4 4l4-4M4 19h16"/></svg>';

        const unifiedGrid = document.getElementById('sub-unified-grid');
        const rawRoot = document.getElementById('sub-raw-sources');
        const fallbackBadgeSvg = '<svg viewBox="0 0 24 24" width="20" height="20" fill="none" stroke="#fff" stroke-width="2.1" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="9"/><path d="M3 12h18M12 3a14 14 0 0 1 0 18M12 3a14 14 0 0 0 0 18"/></svg>';
        let added = 0;

        const appendUnifiedCard = ({ title, subtitle, iconBg, iconHtml, fields, files }) => {
          if (!unifiedGrid) return;
          const article = document.createElement('article');
          article.className = 'sub-proto-card sub-unified-card';
          const box = document.createElement('div');
          box.className = 'qr-box';

          const head = document.createElement('div');
          head.className = 'sub-proto-head';
          const idWrap = document.createElement('div');
          idWrap.className = 'sub-proto-id';
          const badge = document.createElement('span');
          badge.className = 'sub-proto-badge';
          badge.style.background = iconBg || 'rgba(7,15,29,0.72)';
          badge.style.color = '#fff';
          badge.innerHTML = iconHtml || fallbackBadgeSvg;

          const textWrap = document.createElement('div');
          textWrap.style.minWidth = '0';
          textWrap.style.flex = '1';
          const tEl = document.createElement('div');
          tEl.className = 'sub-proto-title';
          tEl.textContent = title;
          const subEl = document.createElement('span');
          subEl.className = 'ant-tag sub-proto-sub';
          const bdi = document.createElement('bdi');
          bdi.setAttribute('dir', 'auto');
          bdi.textContent = subtitle;
          subEl.appendChild(bdi);
          textWrap.appendChild(tEl);
          textWrap.appendChild(subEl);

          idWrap.appendChild(badge);
          idWrap.appendChild(textWrap);
          const dot = document.createElement('span');
          dot.className = 'sub-dot';
          dot.setAttribute('title', 'Online');
          head.appendChild(idWrap);
          head.appendChild(dot);

          const actions = document.createElement('div');
          actions.className = 'sub-actions';
          actions.style.gap = '5px';
          actions.style.marginTop = 'auto';

          if (fields && fields.length > 0) {
            const infoBtn = document.createElement('button');
            infoBtn.type = 'button';
            infoBtn.className = (files && files.length > 0) ? 'sub-btn' : 'sub-btn sub-btn-primary';
            infoBtn.style.flex = '1';
            infoBtn.style.display = 'inline-flex';
            infoBtn.style.alignItems = 'center';
            infoBtn.style.justifyContent = 'center';
            infoBtn.style.gap = '4px';
            infoBtn.innerHTML = eyeSvg + '<span>' + infoLabel + '</span>';
            infoBtn.addEventListener('click', () => this.openInfoModal(title, fields, files || []));
            actions.appendChild(infoBtn);
          }

          if (files && files.length > 0) {
            const dlBtn = document.createElement('button');
            dlBtn.type = 'button';
            dlBtn.className = 'sub-btn sub-btn-primary';
            dlBtn.style.flex = '1';
            dlBtn.style.display = 'inline-flex';
            dlBtn.style.alignItems = 'center';
            dlBtn.style.justifyContent = 'center';
            dlBtn.style.gap = '4px';
            dlBtn.innerHTML = dlSvg + '<span>' + dlLabel + (files.length > 1 ? ' (' + files.length + ')' : '') + '</span>';
            dlBtn.addEventListener('click', () => this.handleProtocolDownload(title, files));
            actions.appendChild(dlBtn);
          }

          box.appendChild(head);
          box.appendChild(actions);
          article.appendChild(box);
          unifiedGrid.appendChild(article);
          added += 1;
        };

        if (unifiedGrid && rawRoot) {
          // Clear previously appended unified cards if mounted runs again
          unifiedGrid.querySelectorAll('.sub-unified-card').forEach(n => n.remove());

          // 1) Manual & OpenVPN native cards
          rawRoot.querySelectorAll('.sub-native-card').forEach(card => {
            const h = card.querySelector(':scope > h3');
            const rawTitle = (h ? h.textContent : 'VPN').trim();
            const parts = rawTitle.split('·').map(s => s.trim()).filter(Boolean);
            const title = parts.length > 1 ? parts[parts.length - 1] : rawTitle;
            const subtitle = parts.length > 1 ? parts.slice(0, -1).join(' · ') : (isRtl ? 'اطلاعات اتصال' : 'Credentials');
            const hit = nativeIcons.find(i => rawTitle.toLowerCase().includes(i.match));

            const fields = [];
            const dl = card.querySelector(':scope > dl');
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
            const files = Array.from(card.querySelectorAll('a.sub-config-btn')).map(extractLink).filter(x => x.url);
            if (fields.length === 0 && files.length === 0) return;
            appendUnifiedCard({
              title,
              subtitle,
              iconBg: hit ? hit.bg : 'rgba(7,15,29,0.72)',
              iconHtml: hit ? hit.svg : fallbackBadgeSvg,
              fields,
              files,
            });
          });

          // 2) IKEv2 native tabs (rsa / psk / mschapv2)
          rawRoot.querySelectorAll('.sub-ikev2-source').forEach(src => {
            const mode = src.getAttribute('data-mode') || 'IKEv2';
            const server = src.getAttribute('data-server') || '';
            const username = src.getAttribute('data-username') || '';
            const mobilecfg = src.getAttribute('data-mobilecfg') || '';
            const ca = src.getAttribute('data-ca') || '';
            const fields = [];
            if (server) fields.push({ label: isRtl ? 'آدرس سرور' : 'Host', value: server, secret: false, revealed: false });
            if (username) fields.push({ label: isRtl ? 'نام کاربری' : 'Username', value: username, secret: false, revealed: false });
            const files = [];
            if (mobilecfg) files.push({ url: mobilecfg, filename: 'ikev2-' + mode + '.mobileconfig', label: '.mobileconfig', sizeText: '' });
            if (ca) files.push({ url: ca, filename: 'ikev2-ca.crt', label: 'CA .crt', sizeText: '' });
            if (fields.length === 0 && files.length === 0) return;
            appendUnifiedCard({
              title: 'IKEv2',
              subtitle: mode,
              iconBg: 'rgba(7,15,29,0.72)',
              iconHtml: protoImgHtml('ikev2', 'IKEv2'),
              fields,
              files,
            });
          });

          // 3) Grouped file-only configs (AmneziaWG, GRE, WireGuard if not already linked via wireguard://)
          const hasWgLink = this.links.some(l => (l || '').toLowerCase().startsWith('wireguard://'));
          const fileBuckets = { amneziawg: [], wireguard: [], gre: [], ikev2: [], openvpn: [], other: [] };
          rawRoot.querySelectorAll('.sub-file-downloads a.sub-config-btn').forEach(a => {
            const item = extractLink(a);
            if (!item.url) return;
            const b = classifyConfigFile(item.filename, item.label, item.url);
            if (fileBuckets[b]) fileBuckets[b].push(item);
            else fileBuckets.other.push(item);
          });
          Object.keys(fileBuckets).forEach(key => {
            const files = fileBuckets[key];
            if (!files || files.length === 0) return;
            if (key === 'wireguard' && hasWgLink) return;
            const meta = fileProtoMeta[key] || fileProtoMeta.other;
            appendUnifiedCard({
              title: meta.title,
              subtitle: isRtl ? (files.length + ' فایل کانفیگ') : (files.length + ' config file' + (files.length > 1 ? 's' : '')),
              iconBg: meta.bg,
              iconHtml: meta.svg,
              fields: [],
              files,
            });
          });
        }
        this.extraCardCount = added;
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
      totalProtocolCount() {
        return (this.links ? this.links.length : 0) + (this.extraCardCount || 0);
      },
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
