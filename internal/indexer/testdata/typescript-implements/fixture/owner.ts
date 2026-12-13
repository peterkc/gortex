import { Component } from "./target.js";
export class Editor implements Component {
  cursor(): { line: number } { return { line: 0 }; }
  render(): string { return ""; }
  nested(): object { return { get mark(): boolean { return true; } }; }
}
export class Input { cursor(): number { return 1; } }
