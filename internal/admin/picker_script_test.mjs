// Exercises the models.dev picker script from templates/layout.html against a
// minimal DOM, since the browser is the only other place it runs.
// TestProvidersPickerScript runs this with node; failures print and exit 1.
import fs from 'node:fs';

class ClassList {
  constructor(el) { this.el = el; }
  add(name) { this.el.classes.add(name); }
  remove(name) { this.el.classes.delete(name); }
}

class El {
  constructor(tag) {
    this.tagName = tag; this.attrs = {}; this.children = []; this.classes = new Set();
    this.classList = new ClassList(this); this.hidden = false; this.textContent = '';
    this.value = ''; this.id = ''; this._listeners = {};
  }
  setAttribute(name, value) { this.attrs[name] = String(value); }
  getAttribute(name) { return name in this.attrs ? this.attrs[name] : null; }
  removeAttribute(name) { delete this.attrs[name]; }
  appendChild(child) { this.children.push(child); }
  contains(el) { return this.children.some((c) => c === el || c.contains(el)); }
  addEventListener(type, fn) {
    if (!this._listeners[type]) { this._listeners[type] = []; }
    this._listeners[type].push(fn);
  }
  fire(type, props = {}) {
    const evt = { prevented: false, preventDefault() { this.prevented = true; }, ...props };
    for (const fn of this._listeners[type] || []) { fn(evt); }
    return evt;
  }
  focus() {}
  scrollIntoView() {}
  get options() { return this.children; }
}

const option = (value, text) => {
  const opt = new El('option');
  opt.value = value;
  opt.textContent = text;
  return opt;
};

const box = new El('input');
box.setAttribute('list', 'devproviders');
const data = new El('datalist');
// cloudflare sorts first and shares its destination with openrouter, so a full
// "openrouter" type is the case where completing would post the wrong entry.
data.appendChild(option('cloudflare', 'Cloudflare \u00b7 https://openrouter.ai/api/v1'));
data.appendChild(option('deepseek', 'DeepSeek \u00b7 https://api.deepseek.com/'));
data.appendChild(option('openrouter', 'OpenRouter \u00b7 https://openrouter.ai/api/v1'));
const list = new El('div');
list.hidden = true; // rendered hidden by the template until there is a match
const outside = new El('div');
const byID = { dev_id: box, devproviders: data, 'dev-providers': list };
const document = {
  _listeners: {},
  getElementById: (id) => byID[id] || null,
  createElement: (tag) => new El(tag),
  addEventListener(type, fn) {
    if (!this._listeners[type]) { this._listeners[type] = []; }
    this._listeners[type].push(fn);
  },
  fire(type, props = {}) {
    for (const fn of this._listeners[type] || []) { fn(props); }
  },
};

const src = fs.readFileSync(new URL('./templates/layout.html', import.meta.url), 'utf8');
const scripts = [...src.matchAll(/<script>([\s\S]*?)<\/script>/g)].map((match) => match[1]);
const picker = scripts.find((block) => block.includes('Type-ahead for the models.dev picker'));
if (!picker) {
  console.log('picker script: no block in layout.html holds the type-ahead');
  process.exit(1);
}
new Function('document', picker)(document);

const fails = [];
const check = (ok, msg) => { if (!ok) fails.push(msg); };
const idOf = (opt) => opt.getAttribute('data-id');
const visible = () => list.children.filter((opt) => !opt.hidden);
const active = () => list.children.find((opt) => opt.attrs['aria-selected'] === 'true');

check(box.getAttribute('list') === null, 'the script leaves the native datalist in charge');
check(box.getAttribute('role') === 'combobox', 'the script does not mark the field as a combobox');
check(list.hidden, 'the list is open on load');

box.fire('focus');
check(list.hidden, 'focus opens the panel, covering the fields below it');

const shiftArrow = box.fire('keydown', { key: 'ArrowDown', shiftKey: true });
check(list.hidden && !shiftArrow.prevented, 'Shift+ArrowDown is swallowed instead of selecting text');

box.value = 'zzz';
box.fire('input');
const deadArrow = box.fire('keydown', { key: 'ArrowDown' });
check(list.hidden && !deadArrow.prevented, 'an arrow key is swallowed when nothing matches');

box.value = '';
box.fire('input');
box.fire('keydown', { key: 'ArrowDown' });
check(!list.hidden && visible().length === 3, 'ArrowDown on an empty field does not open the whole list');
check(active() && idOf(active()) === 'cloudflare', 'ArrowDown on an empty field does not select the first entry');
box.fire('keydown', { key: 'ArrowDown' });
check(active() && idOf(active()) === 'deepseek', 'a second ArrowDown does not move the selection');
box.fire('keydown', { key: 'ArrowUp' });
check(active() && idOf(active()) === 'cloudflare', 'ArrowUp does not wrap to the last entry');
const ime = box.fire('keydown', { key: 'Enter', isComposing: true });
check(box.value === '' && !ime.prevented, 'an IME composition Enter picks an entry');
box.fire('keydown', { key: 'Escape' });
check(list.hidden, 'Escape does not close the list');

box.value = 'router';
box.fire('input');
check(!list.hidden && visible().length === 2, 'a name substring does not narrow the list');

box.value = '';
box.fire('input');
check(list.hidden, 'clearing the query leaves the panel open');

box.value = 'deep';
box.fire('input');
check(visible().length === 1 && idOf(visible()[0]) === 'deepseek', 'an id substring does not narrow the list');
box.fire('keydown', { key: 'Enter' });
check(box.value === 'deepseek', `Enter did not fill the first match: ${box.value}`);
check(list.hidden, 'the list stays open after Enter');
check(box.getAttribute('aria-expanded') === 'false' && box.getAttribute('aria-activedescendant') === null,
  'the ARIA state is not reset when closing');

box.value = 'openrouter';
box.fire('input');
check(active() && idOf(active()) === 'cloudflare', 'the collision case does not select the first match');
const enter = box.fire('keydown', { key: 'Enter' });
check(box.value === 'openrouter', `Enter overwrote the fully typed id: ${box.value}`);
check(list.hidden && !enter.prevented, 'Enter on a fully typed id does not let the form submit');

box.value = 'router';
box.fire('input');
const press = visible()[1].fire('mousedown');
check(press.prevented, 'mousedown is not prevented, so the input blurs before the pick');
check(box.value === 'router', 'mousedown alone picks before the click can');
visible()[1].fire('click');
check(box.value === 'openrouter' && list.hidden, `a click did not fill the id: ${box.value}`);

box.value = 'router';
box.fire('input');
visible()[0].fire('mouseover');
box.fire('keydown', { key: 'Enter' });
check(box.value === 'cloudflare', `Enter did not fill the hovered entry: ${box.value}`);

box.value = 'deep';
box.fire('input');
document.fire('pointerdown', { target: outside });
check(list.hidden, 'a click outside the picker leaves it open over the form');

box.value = 'deep';
box.fire('input');
document.fire('pointerdown', { target: visible()[0] });
check(!list.hidden, 'a click inside the picker closes it before it can pick');

box.fire('blur');
check(list.hidden, 'blur does not close the list');

box.value = 'zzz';
box.fire('input');
check(list.hidden, 'the list stays open with no match');

if (fails.length) {
  console.log(`picker script:\n${fails.map((msg) => `  ${msg}`).join('\n')}`);
  process.exit(1);
}
