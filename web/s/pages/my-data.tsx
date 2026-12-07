import { useSignal } from "@preact/signals";
import { tg } from "../../shared/tg";
import { Banner, Cell, Section } from "../components";
import { beginDeleteMyData, call, deletingMyData, endDeleteMyData, useNavigate } from "../store";
import { settingsText } from "../text";
import { PageTitle } from "./common";

export function MyDataPage() {
  const text = settingsText();
  const navigate = useNavigate();
  const banner = useSignal("");

  async function deleteMyData() {
    const confirmed = await tg.showPopup({
      title: text.deleteMyDataTitle,
      message: text.deleteMyDataMessage,
      confirmText: text.delete,
      cancelText: text.cancel,
    });
    if (!confirmed || !beginDeleteMyData()) {
      return;
    }
    banner.value = "";
    const result = await call("POST", "/api/v1/me/delete", { confirm: true });
    endDeleteMyData();
    if (result.ok) {
      navigate({ type: "finish", page: { kind: "deleted" } });
    } else {
      banner.value = result.message;
    }
  }

  return (
    <>
      {banner.value && <Banner message={banner.value} />}
      <PageTitle>{text.myData}</PageTitle>
      <Section>
        <Cell title={text.viewPrivacy} tone="link" chevron onClick={() => navigate({ type: "push", page: { kind: "privacy" } })} />
      </Section>
      <Section footer={text.myDataFooter}>
        <Cell title={text.deleteMyData} tone="danger" disabled={deletingMyData.value} onClick={() => void deleteMyData()} />
      </Section>
    </>
  );
}
