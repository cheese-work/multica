// CHE-12621 (CHE-12512): the `99zzzz` slot family of migration prefixes, shared by
// migration-order-check.mjs and migration-prefix-check.mjs.
//
// The runner applies `up` files in byte order of the file name. Every numeric prefix sorts
// before `99zzzz`, so the fork hands out slots inside it. Slot order is byte order:
//   99zzzz00 .. 99zzzz99   two digits (indexes 0..99; the original range)
//   99zzzza0 .. 99zzzzz9   one letter, one digit (indexes 100..359; the next range)
// A digit sorts before a letter, so `99zzzza0` sorts after `99zzzz99`, and after every slot
// before it. The range ends at `99zzzzz9`; after that a new scheme needs its own decision.
export const SLOT_FAMILY = "99zzzz";
export const SLOT = /^99zzzz(?:([0-9]{2})|([a-z])([0-9]))$/;
export const LAST_SLOT_INDEX = 100 + 26 * 10 - 1;
// Warn when this many slots or fewer remain after the highest one taken.
export const LOW_SLOT_THRESHOLD = 20;

export function slotIndex(prefix) {
  const m = SLOT.exec(prefix);
  if (!m) return null;
  return m[1] !== undefined ? Number(m[1]) : 100 + (m[2].charCodeAt(0) - 97) * 10 + Number(m[3]);
}

export function slotName(index) {
  if (!Number.isInteger(index) || index < 0 || index > LAST_SLOT_INDEX) return null;
  if (index < 100) return `${SLOT_FAMILY}${String(index).padStart(2, "0")}`;
  const n = index - 100;
  return `${SLOT_FAMILY}${String.fromCharCode(97 + Math.floor(n / 10))}${n % 10}`;
}

// Returns a reason when a stem prefix is malformed, else null. A prefix starts with a digit and holds
// only digits and lowercase letters; one that claims the slot family must be a real slot.
export function prefixProblem(prefix) {
  if (!/^[0-9][0-9a-z]*$/.test(prefix)) return `prefix ${prefix} must start with a digit and hold only digits and lowercase letters`;
  if (prefix.startsWith(SLOT_FAMILY) && slotIndex(prefix) === null) {
    return `prefix ${prefix} is in the ${SLOT_FAMILY} family but is not a slot (99zzzz00-99zzzz99 or 99zzzza0-99zzzzz9)`;
  }
  return null;
}
