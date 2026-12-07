import { useSignal } from "@preact/signals";
import { render } from "preact";
import "../shared/theme.css";
import { tg } from "../shared/tg";

function App() {
  const name = useSignal("YaBot");
  return <main class="app">{name.value}</main>;
}

const root = document.getElementById("app");
if (root) {
  render(<App />, root);
}
tg.setHeaderColor("secondary_bg_color");
tg.setBackgroundColor("secondary_bg_color");
tg.ready();
