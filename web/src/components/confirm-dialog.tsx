import { Button } from "@heroui/react/button";
import { Modal } from "@heroui/react/modal";

export function ConfirmDialog({
  open,
  title,
  description,
  confirmLabel = "確認",
  cancelLabel = "取消",
  danger = true,
  busy = false,
  onConfirm,
  onClose,
}: {
  open: boolean;
  title: string;
  description: string;
  confirmLabel?: string;
  cancelLabel?: string;
  danger?: boolean;
  busy?: boolean;
  onConfirm: () => void;
  onClose: () => void;
}) {
  return (
    <Modal.Backdrop
      isOpen={open}
      onOpenChange={(isOpen) => {
        if (!isOpen && !busy) onClose();
      }}
      isDismissable={!busy}
    >
      <Modal.Container size="sm" placement="center">
        <Modal.Dialog>
          <Modal.Header>
            <Modal.Heading>{title}</Modal.Heading>
          </Modal.Header>
          <Modal.Body>
            <p className="text-sm text-soft">{description}</p>
          </Modal.Body>
          <Modal.Footer className="flex justify-end gap-2">
            <Button variant="secondary" isDisabled={busy} onPress={onClose}>
              {cancelLabel}
            </Button>
            <Button
              variant={danger ? "danger" : "primary"}
              isDisabled={busy}
              onPress={onConfirm}
            >
              {busy ? "處理中…" : confirmLabel}
            </Button>
          </Modal.Footer>
        </Modal.Dialog>
      </Modal.Container>
    </Modal.Backdrop>
  );
}
