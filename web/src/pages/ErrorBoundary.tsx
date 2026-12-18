import { Component, ReactNode } from "react";
import { StatusPage } from "../components/status-page";

interface Props {
  children: ReactNode;
}
interface State {
  error: Error | null;
}

// ErrorBoundary：單頁渲染崩潰時顯示錯誤提示而非整站白屏，
// 並提供復原入口。
export default class ErrorBoundary extends Component<Props, State> {
  state: State = { error: null };

  static getDerivedStateFromError(error: Error): State {
    return { error };
  }

  componentDidCatch(error: Error) {
    console.error("頁面渲染錯誤:", error);
  }

  render() {
    if (this.state.error) {
      return (
        <StatusPage
          code={500}
          message={this.state.error.message || String(this.state.error)}
          onRetry={() => this.setState({ error: null })}
        />
      );
    }
    return this.props.children;
  }
}
