import express from 'express';
const app = express();
export function getWidget(req, res) { res.json({ name: 'widget' }); }
export function getOther(req, res) { res.json({ name: 'other' }); }
app.get('/p2/widget', getWidget);
app.get('/p2/other', getOther);

export function duplicateA(req, res) { res.json({ name: 'a' }); }
export function duplicateB(req, res) { res.json({ name: 'b' }); }
app.get('/p2/duplicate', duplicateA);
app.get('/p2/duplicate', duplicateB);

export async function selfPair(req, res) {
    return fetch('/p2/self');
}
app.get('/p2/self', selfPair);
