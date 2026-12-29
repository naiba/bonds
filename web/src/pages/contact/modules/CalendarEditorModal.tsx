import { useState } from "react";
import { Modal, type ModalProps } from "antd";

// Keep the shell only through its exit animation. Ant Design otherwise
// freezes the closing form, while an always forced dialog leaves a hidden
// submit button mounted even before the first edit.
export default function CalendarEditorModal(
  props: Omit<ModalProps, "afterClose" | "forceRender">,
) {
  const [mounted, setMounted] = useState(false);
  if (props.open && !mounted) setMounted(true);
  if (!mounted) return null;
  return <Modal {...props} forceRender afterClose={() => setMounted(false)} />;
}
