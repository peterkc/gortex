export interface Runner { run(): void; }
export class Worker implements Runner {
    value = "real";
    run(): void {}
}
