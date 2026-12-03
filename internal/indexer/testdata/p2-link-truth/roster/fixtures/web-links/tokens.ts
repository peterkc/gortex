import { Injectable, Inject } from '@nestjs/common';
import { Token as RealToken } from './real';
@Injectable()
export class Consumer { constructor(@Inject(RealToken) value: unknown) {} }
@Injectable()
export class AmbiguousConsumer { constructor(@Inject(MissingToken) value: unknown) {} }

@UnknownDecorator()
export class UnboundAnnotation {}
