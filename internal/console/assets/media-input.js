class TalkInput extends AudioWorkletProcessor {
  process(inputs) {
    const channel = inputs[0]?.[0];
    if (channel) {
      const pcm = Int16Array.from(channel, value => Math.round(Math.max(-1, Math.min(1, value)) * 32767));
      this.port.postMessage(pcm, [pcm.buffer]);
    }
    return true;
  }
}
registerProcessor('talk-input', TalkInput);
