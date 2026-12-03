export async function loadWidget() { return fetch('/p2/widget'); }
export async function unknown(path) { return fetch(path); }
export async function duplicate() { return fetch('/p2/duplicate'); }
