import { Child } from './real.jsx';
import { Child as OtherChild } from './other.jsx';
export function App() { return <Child />; }
export function Dynamic({ Component }) { return <Component />; }
export function Alias() { return <OtherChild />; }
