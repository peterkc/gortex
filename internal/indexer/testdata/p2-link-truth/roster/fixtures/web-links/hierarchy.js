export class Parent { run() {} }
export class Other { run() {} }
export class Child extends Parent { run() {} }
export function Build() { return new Parent(); }
export function Dynamic(Base) {
    class Unknown extends Base { run() {} }
    return new Base();
}
export function UnknownReference(receiver) { return receiver.work; }
