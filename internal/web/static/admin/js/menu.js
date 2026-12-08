// The "more" menu on each channel card.
//
// A menu button ([data-menu-toggle]) opens the [data-menu] beside it. The
// items are ordinary [data-action] buttons, so main.js's card handler runs them
// exactly as it ran the buttons they replaced; this file only opens, closes and
// moves focus. All listeners are delegated from the document, because cards are
// added and removed on any poll tick.
//
// Keyboard: Enter, Space or ArrowDown on the button opens the menu on its first
// item, ArrowUp on its last; inside, the arrows, Home and End move between
// items, Escape closes and returns to the button, and Tab closes. A click
// outside closes it. At most one menu is open.

/** The open menu as { toggle, menu }, or null. */
let open = null;

function items(menu) {
  return [...menu.querySelectorAll('[role="menuitem"]')].filter(el => !el.hidden && !el.disabled);
}

function openMenu(toggle, focus) {
  if (open && open.toggle === toggle) return;
  closeMenu(false);
  const menu = toggle.parentElement.querySelector('[data-menu]');
  if (!menu) return;
  menu.hidden = false;
  toggle.setAttribute('aria-expanded', 'true');
  open = { toggle, menu };
  const list = items(menu);
  if (focus === 'first' && list.length) list[0].focus();
  if (focus === 'last' && list.length) list[list.length - 1].focus();
}

/** Closes the open menu, if any; refocus returns focus to its button. */
function closeMenu(refocus) {
  if (!open) return;
  const { toggle, menu } = open;
  open = null;
  menu.hidden = true;
  toggle.setAttribute('aria-expanded', 'false');
  if (refocus) toggle.focus();
}

function move(delta) {
  const list = items(open.menu);
  if (!list.length) return;
  const at = list.indexOf(document.activeElement);
  let next;
  if (delta === 'first') next = 0;
  else if (delta === 'last') next = list.length - 1;
  else next = (at + delta + list.length) % list.length;
  list[next].focus();
}

export function initMenus() {
  // Capture phase: the menu must close before main.js runs the chosen action,
  // which may open the confirmation dialog (dialog.js) or a drawer over it.
  document.addEventListener('click', e => {
    const toggle = e.target.closest('[data-menu-toggle]');
    if (toggle) {
      if (open && open.toggle === toggle) closeMenu(false);
      // A keyboard "click" (Enter or Space) has no pointer, detail 0: start on
      // the first item so the arrows work at once.
      else openMenu(toggle, e.detail === 0 ? 'first' : null);
      return;
    }
    if (!open) return;
    const item = e.target.closest('[role="menuitem"]');
    if (item && open.menu.contains(item)) closeMenu(true);
    else if (!open.menu.contains(e.target)) closeMenu(false);
  }, true);

  document.addEventListener('keydown', e => {
    const toggle = e.target.closest && e.target.closest('[data-menu-toggle]');
    if (toggle && (e.key === 'ArrowDown' || e.key === 'ArrowUp')) {
      e.preventDefault();
      if (open && open.toggle === toggle) move(e.key === 'ArrowDown' ? 'first' : 'last');
      else openMenu(toggle, e.key === 'ArrowDown' ? 'first' : 'last');
      return;
    }
    if (!open) return;
    const inside = open.menu.contains(e.target) || open.toggle === e.target;
    if (!inside) return;
    switch (e.key) {
      case 'Escape':
        // Stops overlay.js's Escape handler from also acting on this key.
        e.stopPropagation();
        closeMenu(true);
        break;
      case 'Tab':
        closeMenu(false);
        break;
      case 'ArrowDown': e.preventDefault(); move(1); break;
      case 'ArrowUp': e.preventDefault(); move(-1); break;
      case 'Home': e.preventDefault(); move('first'); break;
      case 'End': e.preventDefault(); move('last'); break;
      default:
    }
  }, true);
}
