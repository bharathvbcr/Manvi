"""Per-optimizer-step cache for detached PEFT DoRA norms. No global patching."""
import hashlib
from pathlib import Path
from types import MethodType

import torch
from peft.tuners.lora import dora
from peft.tuners.lora.layer import Linear

PIN = '07d514fd057d8aa9ec7b89bec3f3fbd04862951c1a8ff73153e833096481ecf5'


def cached_forward(self, x, *, lora_A, lora_B, scaling, base_layer, base_result=None):
    native = dora.DoraLinearLayer.forward
    if (base_result is None or base_layer.bias is not None or self.fan_in_fan_out
            or torch.is_autocast_enabled(x.device.type) or torch.is_inference_mode_enabled()
            or x.dtype != lora_A.weight.dtype or type(base_layer) is not torch.nn.Linear):
        return native(self, x, lora_A=lora_A, lora_B=lora_B, scaling=scaling,
                      base_layer=base_layer, base_result=base_result)
    params = (base_layer.weight, lora_A.weight, lora_B.weight)
    key = (x.dtype, x.device, scaling, tuple((id(p), p._version) for p in params))
    if self._step_norm is None or self._step_norm[0] != key:
        # Same arithmetic as the pinned PEFT implementation; only this denominator is detached.
        with torch.no_grad():
            eye = torch.eye(lora_A.weight.shape[1], device=x.device, dtype=x.dtype)
            delta = lora_B(lora_A(eye)).T
            norm = self.get_weight_norm(base_layer.weight.to(x.dtype), delta, scaling)
            self._step_norm = (key, norm)
    ratio = (self.weight / self._step_norm[1]).view(1, -1)
    return (ratio - 1) * base_result + ratio * lora_B(lora_A(x)) * scaling


def install(model, optimizer):
    if hashlib.sha256(Path(dora.__file__).read_bytes()).hexdigest() != PIN:
        print('DoRA cache disabled: PEFT revision changed')
        return 0
    layers = []
    for module in model.modules():
        if not isinstance(module, Linear) or not module.use_dora.get('default'):
            continue
        mag = module.lora_magnitude_vector['default']
        if (type(mag) is not dora.DoraLinearLayer or hasattr(mag, '_step_norm')
                or not isinstance(module.lora_dropout['default'], torch.nn.Identity)):
            continue
        mag._step_norm = None
        mag.forward = MethodType(cached_forward, mag)
        layers.append(mag)

    def clear(*_):
        for mag in layers:
            mag._step_norm = None

    # Fused optimizer updates need not bump tensor versions on every backend.
    optimizer.register_step_post_hook(clear)
    return len(layers)
