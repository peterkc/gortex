export interface Runner { run(): void; }
export class First implements Runner { run(): void {} }
export class Other implements Runner { run(): void {} }
export class Unknown implements MissingRunner { run(): void {} }
export function UnknownType(x: MissingRunner): MissingRunner { return x; }
export function AnnotateUnknown() {}
