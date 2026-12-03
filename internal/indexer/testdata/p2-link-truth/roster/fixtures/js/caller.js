import {job as realJob} from './real.js';
export function direct() { return realJob(); }
export function dynamic(receiver) { return receiver.work(); }
export function probable(xs) { return xs.slice(0); }
export function local() { const receiver = { work: realJob }; return receiver.work(); }
export function changed(receiver, alternative) { receiver.work = alternative; return receiver.work(); }
