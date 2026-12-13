export interface Marker { marker(): boolean }
export class Marked implements Marker { marker(): boolean { return true; } }
