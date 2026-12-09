function outer() {
  function F() { return 1; }
  return F();
}
export function F() { return 2; }