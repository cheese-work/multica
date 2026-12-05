import { Bar, BarChart, XAxis, YAxis } from "recharts";
import { type Message, validate } from "./wire";

// The host supplies the approval target and action; the agent never supplies either.
export function SpikeSurface({ message, onApprove, labels }: { message: Message; onApprove: () => void; labels: { suggestion: string; approve: string } }) {
  const root = validate(message).createSurface.components[0];
  if (root.component === "Chart") return <figure><figcaption>{root.title}</figcaption><BarChart width={400} height={200} data={root.values.map((value, index) => ({ index: index + 1, value }))}><XAxis dataKey="index" /><YAxis /><Bar dataKey="value" /></BarChart></figure>;
  return <section aria-label={labels.suggestion}><p>{root.text}</p><button type="button" onClick={(event) => {
    if (event.nativeEvent.isTrusted && navigator.userActivation?.isActive) onApprove();
  }}>{labels.approve}</button></section>;
}
