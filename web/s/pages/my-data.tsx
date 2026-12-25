import { useSignal } from "@preact/signals";
import { tg } from "../../shared/tg";
import { Banner, Cell, Section } from "../components";
import { deleteMyData } from "../language";
import { dataDeleted } from "../shown";
import { useNavigate } from "../store";
import { settingsText } from "../text";
import { PageTitle } from "./common";

export function MyDataPage() {
  const text = settingsText();
  const navigate = useNavigate();
  const deleting = useSignal(false);
  const banner = useSignal("");

  async function confirmDelete() {
    const confirmed = await tg.showPopup({
      title: text.deleteMyDataTitle,
      message: text.deleteMyDataMessage,
      confirmText: text.delete,
      cancelText: text.cancel,
    });
    if (!confirmed || deleting.value) {
      return;
    }
    deleting.value = true;
    banner.value = "";
    const result = await deleteMyData();
    deleting.value = false;
    if (result.ok) {
      navigate({ type: "finish", page: { kind: "deleted" } });
      dataDeleted();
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
        <Cell title={text.deleteMyData} tone="danger" disabled={deleting.value} onClick={() => void confirmDelete()} />
      </Section>
    </>
  );
}
