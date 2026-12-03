import {Worker as Local} from './real/item';
import type {Runner} from './real/item';
import {Worker as Decoy} from './decoy/item';
export function use(): Local {
    const w: Local = new Local();
    w.run();
    w.value = 'changed';
    const value = w.value;
    return w;
}
export function dynamic(w: Local | Decoy) { w.run(); }
export function platform(xs: string[]) { return xs.slice(0); }
class Box { slice(n: number): number { return n; } }
export function shadow(b: Box) { return b.slice(0); }
class Worker { run(): void {} }
export function local(w: Worker) { w.run(); }
export class More extends Local implements Runner {
    override run(): void { super.run(); }
}
