import { EventEmitter } from 'node:events';
const emitter = new EventEmitter();
export function publish() { emitter.emit('p2.ready'); }
export function subscribe() { emitter.on('p2.ready', () => {}); }
export function publishUnknown(topic) { emitter.emit(topic); }
export function subscribeUnknown(topic, handler) { emitter.on(topic, handler); }
