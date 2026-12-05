
function __nativeFn(name, impl) {
  const f = impl || function () {};
  try { Object.defineProperty(f, 'name', { value: name }); } catch (e) {}
  f.toString = () => 'function ' + name + '() { [native code] }';
  return f;
}
function __setGlobal(name, value) {
  try { Object.defineProperty(globalThis, name, { value, writable: true, configurable: true }); }
  catch (e) { globalThis[name] = value; }
}
const __VOID = new Set(['br', 'img', 'hr', 'meta', 'input', 'link']);
const __BLOCK = new Set([
  'address', 'article', 'aside', 'blockquote', 'div', 'dl', 'fieldset',
  'figure', 'footer', 'form', 'h1', 'h2', 'h3', 'h4', 'h5', 'h6', 'header',
  'hr', 'li', 'main', 'nav', 'ol', 'p', 'pre', 'section', 'table', 'ul',
]);
function __parse(html) {
  const root = { tag: '#root', kids: [] };
  const stack = [root];
  const closeOpen = (tag) => {
    for (let k = stack.length - 1; k > 0; k--) {
      if (stack[k].tag === tag) { stack.length = k; return true; }
    }
    return false;
  };
  let i = 0;
  while (i < html.length) {
    if (html[i] === '<') {
      const end = html.indexOf('>', i);
      if (end === -1) break;
      if (html[i + 1] === '/') {
        const tag = html.slice(i + 2, end).trim().toLowerCase();
        if (tag === 'br') {
          stack[stack.length - 1].kids.push({ tag: 'br', kids: [] });
        } else if (!closeOpen(tag) && tag === 'p') {
          stack[stack.length - 1].kids.push({ tag: 'p', kids: [] });
        }
      } else {
        const src = html.slice(i + 1, end);
        const tag = (src.trim().split(/\s+/)[0] || '').toLowerCase().replace(/\/$/, '');
        if (tag) {
          if (__BLOCK.has(tag)) closeOpen('p');
          if (tag === 'li') closeOpen('li');
          const el = { tag, kids: [] };
          stack[stack.length - 1].kids.push(el);
          if (!__VOID.has(tag) && !/\/\s*$/.test(src)) stack.push(el);
        }
      }
      i = end + 1;
    } else {
      const next = html.indexOf('<', i);
      const text = html.slice(i, next === -1 ? html.length : next);
      if (text) stack[stack.length - 1].kids.push({ text });
      i = next === -1 ? html.length : next;
    }
  }
  return root;
}
function __serialize(nodes) {
  let out = '';
  for (const nd of nodes) {
    if (nd.text !== undefined) { out += nd.text; continue; }
    if (__VOID.has(nd.tag)) { out += '<' + nd.tag + '>'; continue; }
    out += '<' + nd.tag + '>' + __serialize(nd.kids || []) + '</' + nd.tag + '>';
  }
  return out;
}
function __textOf(nodes) {
  let out = '';
  for (const nd of nodes) {
    if (nd.text !== undefined) out += nd.text;
    else out += __textOf(nd.kids || []);
  }
  return out;
}
class __Element {}
class __HTMLElement extends __Element {}
class __HTMLDivElement extends __HTMLElement {}
class __HTMLIFrameElement extends __HTMLElement {}
function __NodeList(items) {
  const vals = items || [];
  for (let i = 0; i < vals.length; i++) this[i] = vals[i];
  this.length = vals.length;
}
__NodeList.prototype.item = function (i) { return this[i] || null; };
Object.defineProperty(__NodeList, 'name', { value: 'NodeList' });
__NodeList.prototype.forEach = function (fn) { for (let i = 0; i < this.length; i++) fn(this[i], i, this); };
function __descendants(el) {
  const out = [];
  const walk = (kids) => {
    for (const k of kids || []) {
      if (k && (k.tag || k.tagName)) {
        out.push(k);
        walk(k.kids || k._kids);
      }
    }
  };
  walk(el._kids);
  return out;
}
function __queryAll(el, sel) {
  const all = __descendants(el);
  const s = String(sel || '*').trim();
  if (s === '*') return all;
  const tag = s.toLowerCase();
  return all.filter(
    (k) => (k.tag || String(k.tagName || '').toLowerCase()) === tag
  );
}
function __makeEl(tag) {
  const t = String(tag || 'div').toLowerCase();
  const el = t === 'iframe' ? new __HTMLIFrameElement() : t === 'div' ? new __HTMLDivElement() : new __HTMLElement();
  el.tagName = t.toUpperCase();
  el.nodeName = el.tagName;
  el.nodeType = 1;
  el._kids = [];
  el.style = {
    cssText: '',
    display: 'inline-block',
    getPropertyValue: __nativeFn('getPropertyValue', (p) => String(p).toLowerCase() === 'display' ? 'inline-block' : ''),
  };
  el.offsetWidth = 24; el.offsetHeight = 24;
  el.scrollHeight = 24; el.scrollWidth = 24;
  el.clientWidth = 24; el.clientHeight = 24;
  Object.defineProperty(el, 'innerHTML', {
    get() { return __serialize(el._kids); },
    set(v) { el._kids = __parse(String(v)).kids; },
    configurable: true,
  });
  Object.defineProperty(el, 'textContent', {
    get() { return __textOf(el._kids); },
    set(v) { el._kids = [{ text: String(v) }]; },
    configurable: true,
  });
  Object.defineProperty(el, 'children', {
    get() {
      const kids = el._kids.filter((k) => k && k.tag);
      return { length: kids.length, item(i) { return kids[i] || null; } };
    },
    configurable: true,
  });
  el.getBoundingClientRect = __nativeFn('getBoundingClientRect', () => ({ width: 24, height: 24, top: 0, left: 0, right: 24, bottom: 24, x: 0, y: 0 }));
  el.querySelector = __nativeFn('querySelector', (sel) => __queryAll(el, sel)[0] || null);
  el.querySelectorAll = __nativeFn('querySelectorAll', (sel) => new __NodeList(__queryAll(el, sel)));
  el._attrs = {};
  el.getAttribute = __nativeFn('getAttribute', (n) => {
    const k = String(n).toLowerCase();
    return k in el._attrs ? el._attrs[k] : null;
  });
  el.setAttribute = __nativeFn('setAttribute', (n, v) => {
    el._attrs[String(n).toLowerCase()] = String(v);
  });
  el.appendChild = __nativeFn('appendChild', (c) => { el._kids.push(c); return c; });
  el.removeChild = __nativeFn('removeChild', (c) => {
    const i = el._kids.indexOf(c);
    if (i >= 0) el._kids.splice(i, 1);
    return c;
  });
  if (t === 'iframe') {
    const WindowFn = __nativeFn('Window', function Window() {});
    const cw = { Window: WindowFn, Proxy: Proxy, document: { body: {} } };
    cw.self = cw;
    cw.window = cw;
    cw.top = cw;
    cw.parent = cw;
    Object.defineProperty(cw, 'navigator', {
      get() { return globalThis.navigator; },
    });
    Object.defineProperty(el, 'srcdoc', {
      get() { return el._srcdoc || ''; },
      set(v) { el._srcdoc = String(v); },
    });
    Object.defineProperty(el, 'contentWindow', {
      get() { return cw; },
    });
  }
  return el;
}
const __B64 = 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/=';
function __atob(s) {
  s = String(s).replace(/[\s=]+$/, '');
  let out = '';
  let bits = 0, val = 0;
  for (const ch of s) {
    const idx = __B64.indexOf(ch);
    if (idx === -1) continue;
    val = (val << 6) | idx; bits += 6;
    if (bits >= 8) { bits -= 8; out += String.fromCharCode((val >> bits) & 0xff); }
  }
  return out;
}
function __btoa(s) {
  let out = '';
  for (let i = 0; i < s.length; i += 3) {
    const a = s.charCodeAt(i), b = i + 1 < s.length ? s.charCodeAt(i + 1) : 0, c = i + 2 < s.length ? s.charCodeAt(i + 2) : 0;
    out += __B64[a >> 2] + __B64[((a & 3) << 4) | (b >> 4)] + (i + 1 < s.length ? __B64[((b & 15) << 2) | (c >> 6)] : '=') + (i + 2 < s.length ? __B64[c & 63] : '=');
  }
  return out;
}
async function solveChallenge(rawJs, ua, profile) {
  const P = Object.assign({
    platform: 'Linux armv8l', screenW: 390, screenH: 844,
    innerW: 390, innerH: 844, dpr: 2.625, touch: 5, hw: 8, mem: 4,
    feTag: '', feSha: '',
    csp: "default-src 'none'; script-src 'unsafe-inline';",
    sandbox: 'allow-scripts allow-same-origin',
  }, typeof profile === 'string' ? JSON.parse(profile) : (profile || {}));
  const bodyKids = [];
  const jsaDoc = {
    body: {},
    querySelector: __nativeFn('querySelector', (sel) => {
      if (String(sel).includes('Content-Security-Policy')) {
        return {
          getAttribute: __nativeFn('getAttribute', (n) =>
            n === 'content' ? P.csp : null),
        };
      }
      return null;
    }),
    querySelectorAll: __nativeFn('querySelectorAll', () => new __NodeList([])),
  };
  let jsaEl = null;
  const documentObj = {
    body: {
      children: bodyKids,
      appendChild: __nativeFn('appendChild', (el) => { bodyKids.push(el); return el; }),
      removeChild: __nativeFn('removeChild', (el) => {
        const i = bodyKids.indexOf(el);
        if (i >= 0) bodyKids.splice(i, 1);
        return el;
      }),
    },
    documentElement: { clientWidth: P.innerW, clientHeight: P.innerH },
    createElement: __nativeFn('createElement', (tag) => __makeEl(tag)),
    querySelector: __nativeFn('querySelector', (sel) => {
      if (sel === '#jsa') {
        if (!jsaEl) {
          jsaEl = __makeEl('iframe');
          Object.defineProperty(jsaEl, 'contentDocument', { get() { return jsaDoc; } });
          if (typeof jsaEl.setAttribute === 'function') {
            jsaEl.setAttribute('sandbox', P.sandbox);
          }
        }
        return jsaEl;
      }
      return null;
    }),
    querySelectorAll: __nativeFn('querySelectorAll', () => new __NodeList([])),
  };
  const gcs = __nativeFn('getComputedStyle', () => ({
    getPropertyValue: __nativeFn('getPropertyValue', (p) => String(p).toLowerCase() === 'display' ? 'inline-block' : ''),
  }));
  const windowObj = {
    document: documentObj,
    getComputedStyle: gcs,
    parseInt, parseFloat, Error, Math, Array, Object, String, Number, JSON, Promise, Symbol,
    isFinite, isNaN, decodeURIComponent, encodeURIComponent,
    innerWidth: P.innerW, innerHeight: P.innerH, outerWidth: P.screenW, outerHeight: P.screenH,
    devicePixelRatio: P.dpr,
    length: 1,
    history: { length: 2, state: null, scrollRestoration: 'auto' },
    screen: { width: P.screenW, height: P.screenH, availWidth: P.screenW, availHeight: P.screenH, colorDepth: 24, pixelDepth: 24 },
  };
  Object.defineProperty(windowObj, Symbol.toStringTag, { get: () => 'Window' });
  windowObj.top = windowObj; windowObj.self = windowObj;
  windowObj.window = windowObj; windowObj.parent = windowObj;
  windowObj.Window = __nativeFn('Window', function Window() {});
  const navObj = {
    userAgent: ua,
    webdriver: false,
    language: 'en-US',
    languages: ['en-US', 'en'],
    platform: P.platform,
    vendor: 'Google Inc.',
    hardwareConcurrency: P.hw,
    maxTouchPoints: P.touch,
    cookieEnabled: true,
    deviceMemory: P.mem,
    plugins: { length: 5 },
    mimeTypes: { length: 2 },
  };
  windowObj.navigator = navObj;
  __setGlobal('document', documentObj);
  __setGlobal('window', windowObj);
  __setGlobal('self', windowObj);
  __setGlobal('top', windowObj);
  __setGlobal('parent', windowObj);
  __setGlobal('getComputedStyle', gcs);
  __setGlobal('Element', __Element);
  __setGlobal('HTMLElement', __HTMLElement);
  __setGlobal('HTMLDivElement', __HTMLDivElement);
  __setGlobal('HTMLIFrameElement', __HTMLIFrameElement);
  __setGlobal('NodeList', __NodeList);
  __setGlobal('atob', __atob);
  __setGlobal('btoa', __btoa);
  __setGlobal('navigator', navObj);
  if (P.feTag) {
    __setGlobal('__DDG_BE_VERSION__', P.feTag);
    windowObj.__DDG_BE_VERSION__ = P.feTag;
  }
  if (P.feSha) {
    __setGlobal('__DDG_FE_CHAT_HASH__', P.feSha);
    windowObj.__DDG_FE_CHAT_HASH__ = P.feSha;
  }
  for (const k of Object.keys(windowObj)) {
    try { globalThis[k] = windowObj[k]; } catch (e) {}
  }
  try {
    Object.defineProperty(globalThis, Symbol.toStringTag, { value: 'Window', configurable: true });
  } catch (e) {}
  globalThis.window = globalThis;
  globalThis.self = globalThis;
  globalThis.top = globalThis;
  globalThis.parent = globalThis;
  globalThis.document = documentObj;
  globalThis.navigator = navObj;
  __setGlobal('window', globalThis);
  __setGlobal('self', globalThis);
  __setGlobal('top', globalThis);
  __setGlobal('parent', globalThis);
  const result = await eval(rawJs);
  if (!result || !Array.isArray(result.client_hashes)) throw new Error('challenge returned invalid payload');
  return result;
}
