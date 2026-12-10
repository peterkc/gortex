function outer() {
  function F() { return 1; }
  return F();
}
const api = { F: () => 2 };
const { F } = api;
export { F };